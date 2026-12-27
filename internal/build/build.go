// Package build turns a checked-out repository into bootable Firecracker
// artifacts: a kraft-built unikernel (+ optional initramfs), or a Linux microVM
// rootfs (ext4) produced from a Dockerfile.
package build

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"firestarter/internal/store"
)

type Artifacts struct {
	Kernel    string
	Initrd    string
	Rootfs    string
	EntryArgs string // default application arguments discovered during the build
	EnvDrive  bool   // init reads env from the env drive (microVM)
	Agent     bool   // the guest agent is in the rootfs (microVM)
	Image     string // image source: the pulled image's id (sha256:...)
}

type Request struct {
	App      store.App
	Settings store.BuildSettings
	SrcDir   string // repository checkout
	OutDir   string // where artifacts are written
	Tag      string // unique tag for this build
	KraftDir string // isolated KraftKit state (package cache, manifests, sources)
	AgentBin string // guest agent binary copied into microVM rootfs ("" = none)
	Log      io.Writer
	// BuildUser runs kraft as this unprivileged user (see sandbox.go);
	// "" runs it as FireStarter's own user.
	BuildUser    string
	BuildkitHost string // BuildKit for Dockerfile root filesystems of unprivileged kraft builds
}

// ImageRefRe is what an image reference may look like (no leading dash, so it
// cannot be mistaken for a docker flag).
var ImageRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]*$`)

// kraftGlobal returns flags that keep FireStarter's KraftKit state separate from
// the invoking user's and make output non-interactive. KraftKit ignores
// --runtime-dir for its package store, so isolation goes through a dedicated
// --config-dir whose config.yaml points every path into KraftDir.
func kraftGlobal(r Request, sb *sandbox) ([]string, error) {
	f := []string{"--no-prompt", "--log-type", "basic", "--no-check-updates", "--no-color", "--no-emojis"}
	if r.KraftDir == "" {
		return f, nil
	}
	cfgDir := filepath.Join(r.KraftDir, "config")
	cfg := fmt.Sprintf("runtime_dir: %s\npaths:\n    manifests: %s\n    sources: %s\ncollect_anonymous_telemetry: false\n",
		filepath.Join(r.KraftDir, "runtime"), filepath.Join(r.KraftDir, "manifests"), filepath.Join(r.KraftDir, "sources"))
	if sb != nil {
		// The build user's directory: written through os.Root, so a planted
		// symlink cannot redirect root's write.
		rel, err := filepath.Rel(sb.home, cfgDir)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("kraft directory %s is not in the build user's home", r.KraftDir)
		}
		root, err := os.OpenRoot(sb.home)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if err := root.MkdirAll(rel, 0o755); err != nil {
			return nil, err
		}
		for d := rel; d != "."; d = filepath.Dir(d) {
			if err := root.Lchown(d, sb.uid, sb.gid); err != nil {
				return nil, err
			}
		}
		if err := writeInRoot(sb.home, filepath.Join(rel, "config.yaml"), []byte(cfg), 0o644); err != nil {
			return nil, err
		}
		return append(f, "--config-dir", cfgDir), nil
	}
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		return nil, err
	}
	return append(f, "--config-dir", cfgDir), nil
}

func Build(ctx context.Context, r Request) (Artifacts, error) {
	if err := os.MkdirAll(r.OutDir, 0o755); err != nil {
		return Artifacts{}, err
	}
	switch r.App.Kind {
	case store.KindMicroVM:
		return buildMicroVM(ctx, r)
	default:
		return buildUnikernel(ctx, r)
	}
}

func contextDir(r Request) (string, error) {
	dir := filepath.Join(r.SrcDir, filepath.Clean("/"+r.App.Build.ContextDir))
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("context directory %q not found in repository", r.App.Build.ContextDir)
	}
	// The repository decides what the path is: a symlink out of the checkout
	// would make the build read (and bake into the image) host files.
	real, err1 := filepath.EvalSymlinks(dir)
	src, err2 := filepath.EvalSymlinks(r.SrcDir)
	if err1 != nil || err2 != nil || (real != src && !strings.HasPrefix(real, src+string(filepath.Separator))) {
		return "", fmt.Errorf("context directory %q leads outside the repository", r.App.Build.ContextDir)
	}
	return real, nil
}

func runLogged(ctx context.Context, log io.Writer, dir string, env []string, name string, args ...string) error {
	return runAs(ctx, nil, log, dir, env, name, args...)
}

// runAs runs a command, as the build user when sb is set.
func runAs(ctx context.Context, sb *sandbox, log io.Writer, dir string, env []string, name string, args ...string) error {
	fmt.Fprintf(log, "$ %s %s\n", name, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if sb != nil {
		sb.cmd(cmd, env)
		// The whole process group: build scripts may start helpers.
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	} else {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s failed: %w", name, err)
	}
	return nil
}

// copyFile copies a build output. Sources can be repository content, so a
// symlink (to a host file such as the secret key) is refused, not followed.
func copyFile(src, dst string) error {
	if fi, err := os.Lstat(src); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(src))
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(src))
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---------------- unikernel ----------------

type kraftfile struct {
	Runtime  string `yaml:"runtime"`
	Unikraft any    `yaml:"unikraft"`
	Cmd      any    `yaml:"cmd"`
	Rootfs   string `yaml:"rootfs"`
}

func readKraftfile(dir, override string) (kraftfile, error) {
	var kf kraftfile
	candidates := []string{"Kraftfile", "kraft.yaml", "kraft.yml"}
	if override != "" {
		candidates = []string{override}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return kf, err
	}
	defer root.Close()
	for _, c := range candidates {
		// The repository decides what the file is: no symlink out of it.
		raw, err := root.ReadFile(filepath.Clean("/" + c)[1:])
		if err != nil {
			continue
		}
		if err := yaml.Unmarshal(raw, &kf); err != nil {
			return kf, fmt.Errorf("%s is not a valid Kraftfile", c)
		}
		return kf, nil
	}
	return kf, fmt.Errorf("no Kraftfile found in %s", dir)
}

func cmdString(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, 0, len(c))
		for _, p := range c {
			s := fmt.Sprint(p)
			if strings.ContainsAny(s, " \t\"") {
				s = fmt.Sprintf("%q", s)
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func buildUnikernel(ctx context.Context, r Request) (Artifacts, error) {
	var art Artifacts
	dir, err := contextDir(r)
	if err != nil {
		return art, err
	}
	kf, err := readKraftfile(dir, r.App.Build.Kraftfile)
	if err != nil {
		return art, err
	}
	// kernelOut is the final kernel (root's); kraft writes to kernelBuild.
	kernelOut := filepath.Join(r.OutDir, "kernel")
	kernelBuild, scratch := kernelOut, r.OutDir
	var sb *sandbox
	if r.BuildUser != "" {
		if sb, err = newSandbox(r); err != nil {
			return art, err
		}
		defer sb.cleanup()
		if r, err = sb.stage(r); err != nil {
			return art, err
		}
		if dir, err = contextDir(r); err != nil {
			return art, err
		}
		scratch = filepath.Join(sb.work, "out")
		kernelBuild = filepath.Join(scratch, "kernel")
		fmt.Fprintf(r.Log, "building as %s\n", r.BuildUser)
	}
	// take copies a file kraft produced to dst: from the build user's
	// workspace only through copyOut, which refuses links out of it.
	take := func(src, dst string) error {
		if sb != nil {
			return copyOut(sb.work, src, dst)
		}
		if src == dst {
			return nil
		}
		return copyFile(src, dst)
	}
	art.EntryArgs = cmdString(kf.Cmd)
	arch := r.Settings.Arch
	if arch == "" {
		arch = "x86_64"
	}

	kraft := r.Settings.KraftBin
	if kraft == "" {
		kraft = "kraft"
	}
	env := []string{"KRAFTKIT_NO_CHECK_UPDATES=true", "KRAFTKIT_LOG_TYPE=basic", "KRAFTKIT_NO_PROMPT=true"}
	if sb != nil && r.BuildkitHost != "" {
		env = append(env, "KRAFTKIT_BUILDKIT_HOST="+r.BuildkitHost)
	}
	global, err := kraftGlobal(r, sb)
	if err != nil {
		return art, err
	}

	// Runtime-based Kraftfiles (runtime: base:latest, node:21, ...) boot a
	// prebuilt kernel. The registry can list several fc/<arch> images for a tag,
	// which makes `kraft build` refuse to choose without a prompt; pulling the
	// runtime first and building with --no-update resolves it deterministically.
	if strings.HasPrefix(kf.Runtime, "-") { // from the repository: never an option
		return art, fmt.Errorf("invalid runtime %q in the Kraftfile", kf.Runtime)
	}
	if kf.Runtime != "" && kf.Unikraft == nil && r.App.Build.KernelOverride == "" {
		pullDir := filepath.Join(scratch, "runtime")
		os.RemoveAll(pullDir)
		pull := append([]string{"pkg", "pull", kf.Runtime, "--plat", "fc", "--arch", arch, "--output", pullDir}, global...)
		if err := runAs(ctx, sb, r.Log, dir, env, kraft, pull...); err != nil {
			return art, fmt.Errorf("pull runtime %s: %w", kf.Runtime, err)
		}
		k := findKernel(pullDir, "")
		if k == "" {
			return art, fmt.Errorf("runtime %s has no fc/%s kernel", kf.Runtime, arch)
		}
		if sb != nil {
			err = copyOut(sb.work, k, kernelOut)
		} else {
			err = os.Rename(k, kernelOut)
		}
		if err != nil {
			return art, err
		}
		os.RemoveAll(pullDir)
		// Populate the package cache so the build below resolves the same runtime.
		cache := append([]string{"pkg", "pull", kf.Runtime, "--plat", "fc", "--arch", arch}, global...)
		if err := runAs(ctx, sb, r.Log, dir, env, kraft, cache...); err != nil {
			return art, err
		}
	}

	args := append([]string{"build", "--plat", "fc", "--arch", arch}, global...)
	if kf.Unikraft != nil {
		args = append(args, "--kernel", kernelBuild)
	} else if kf.Runtime != "" {
		args = append(args, "--no-update")
	}
	if r.App.Build.Kraftfile != "" {
		args = append(args, "--kraftfile", r.App.Build.Kraftfile)
	}
	if r.App.Build.Target != "" {
		args = append(args, "--target", r.App.Build.Target)
	}
	if r.App.Build.RootfsType != "" {
		args = append(args, "--rootfs-type", r.App.Build.RootfsType)
	}
	if r.App.Build.NoCache {
		args = append(args, "--no-cache")
	}
	for _, k := range sortedKeys(r.App.Build.BuildArgs) {
		args = append(args, "--build-arg", k+"="+r.App.Build.BuildArgs[k])
	}
	args = append(args, r.App.Build.ExtraFlags...)
	args = append(args, ".")
	if err := runAs(ctx, sb, r.Log, dir, env, kraft, args...); err != nil {
		return art, err
	}

	// Kernel: explicit override > built/pulled kernel > .unikraft/build.
	switch {
	case r.App.Build.KernelOverride != "":
		art.Kernel = r.App.Build.KernelOverride
	case kf.Unikraft != nil && kernelBuild != kernelOut && regularIn(kernelBuild):
		if err := take(kernelBuild, kernelOut); err != nil {
			return art, err
		}
		art.Kernel = kernelOut
	case fileExists(kernelOut):
		art.Kernel = kernelOut
	default:
		if k := findKernel(filepath.Join(dir, ".unikraft", "build"), "_fc-"+arch); k != "" {
			if err := take(k, kernelOut); err != nil {
				return art, err
			}
			art.Kernel = kernelOut
		}
	}
	if art.Kernel == "" {
		return art, fmt.Errorf("kraft build finished but no Firecracker kernel was found; check the Kraftfile has an fc/%s target", arch)
	}
	fmt.Fprintf(r.Log, "kernel: %s\n", art.Kernel)

	// Root filesystem (initramfs) produced from the Kraftfile's rootfs / Dockerfile.
	matches, _ := filepath.Glob(filepath.Join(dir, ".unikraft", "build", "initramfs-*"))
	for _, m := range matches {
		if strings.Contains(m, arch) || len(matches) == 1 {
			dst := filepath.Join(r.OutDir, "initrd")
			if err := take(m, dst); err != nil {
				return art, err
			}
			art.Initrd = dst
			fmt.Fprintf(r.Log, "initrd: %s\n", filepath.Base(m))
			break
		}
	}
	return art, nil
}

// regularIn reports whether p exists as a regular file, without following a
// symlink in its last component.
func regularIn(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// findKernel searches dir for an ELF executable, preferring names with suffix and
// excluding debug images.
func findKernel(dir, suffix string) string {
	var best string
	var bestScore int
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || strings.HasSuffix(p, ".dbg") || strings.HasSuffix(p, ".o") {
			return nil
		}
		// Repository content: never follow a link or block on a FIFO that
		// replaced the file after the walk saw it.
		fd, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil
		}
		defer fd.Close()
		if fi, err := fd.Stat(); err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		f, err := elf.NewFile(fd)
		if err != nil {
			return nil
		}
		isExec := f.Type == elf.ET_EXEC
		if !isExec {
			return nil
		}
		score := 1
		name := filepath.Base(p)
		if suffix != "" && strings.HasSuffix(name, suffix) {
			score += 10
		}
		if strings.Contains(name, "kernel") || strings.Contains(name, "_fc") {
			score += 5
		}
		if score > bestScore {
			best, bestScore = p, score
		}
		return nil
	})
	if suffix != "" && bestScore < 10 {
		return ""
	}
	return best
}

// ---------------- microVM (Dockerfile -> ext4) ----------------

type imageConfig struct {
	Entrypoint []string `json:"Entrypoint"`
	Cmd        []string `json:"Cmd"`
	Env        []string `json:"Env"`
	WorkingDir string   `json:"WorkingDir"`
	User       string   `json:"User"`
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func buildMicroVM(ctx context.Context, r Request) (Artifacts, error) {
	var art Artifacts
	docker := r.Settings.DockerBin
	if docker == "" {
		docker = "docker"
	}
	var tag string
	if r.App.Image != "" {
		// Container image source: pull it instead of building a Dockerfile.
		if !ImageRefRe.MatchString(r.App.Image) {
			return art, fmt.Errorf("invalid image reference %q", r.App.Image)
		}
		tag = r.App.Image
		args := []string{"pull"}
		if p := platform(r.Settings.Arch); p != "" {
			args = append(args, "--platform", p)
		}
		if err := runLogged(ctx, r.Log, "", nil, docker, append(args, tag)...); err != nil {
			return art, err
		}
		if id, err := exec.CommandContext(ctx, docker, "image", "inspect", "--format", "{{.Id}}", tag).Output(); err == nil {
			art.Image = strings.TrimSpace(string(id))
			fmt.Fprintf(r.Log, "image %s is %s\n", tag, art.Image)
		}
	} else {
		dir, err := contextDir(r)
		if err != nil {
			return art, err
		}
		dockerfile := r.App.Build.Dockerfile
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		tag = "firestarter/" + r.App.ID + ":" + r.Tag
		args := []string{"build", "-t", tag, "-f", dockerfile}
		if r.App.Build.NoCache {
			args = append(args, "--no-cache")
		}
		for _, k := range sortedKeys(r.App.Build.BuildArgs) {
			args = append(args, "--build-arg", k+"="+r.App.Build.BuildArgs[k])
		}
		args = append(args, r.App.Build.ExtraFlags...)
		args = append(args, ".")
		if err := runLogged(ctx, r.Log, dir, []string{"DOCKER_BUILDKIT=1"}, docker, args...); err != nil {
			return art, err
		}
		defer exec.Command(docker, "rmi", "-f", tag).Run()
	}

	out, err := exec.CommandContext(ctx, docker, "image", "inspect", "--format", "{{json .Config}}", tag).Output()
	if err != nil {
		return art, fmt.Errorf("inspect image: %w", err)
	}
	var ic imageConfig
	json.Unmarshal(bytes.TrimSpace(out), &ic)

	cidRaw, err := exec.CommandContext(ctx, docker, "create", tag).Output()
	if err != nil {
		return art, fmt.Errorf("docker create: %w", err)
	}
	cid := strings.TrimSpace(string(cidRaw))
	defer exec.Command(docker, "rm", "-f", cid).Run()

	rootDir := filepath.Join(r.OutDir, "rootfs.d")
	os.RemoveAll(rootDir)
	os.MkdirAll(rootDir, 0o755)
	defer os.RemoveAll(rootDir)
	fmt.Fprintf(r.Log, "$ docker export %s | tar -x\n", cid[:12])
	exp := exec.CommandContext(ctx, docker, "export", cid)
	tar := exec.CommandContext(ctx, "tar", "--numeric-owner", "-xf", "-", "-C", rootDir)
	pipe, _ := exp.StdoutPipe()
	tar.Stdin = pipe
	tar.Stderr = r.Log
	if err := tar.Start(); err != nil {
		return art, err
	}
	if err := exp.Run(); err != nil {
		return art, fmt.Errorf("docker export: %w", err)
	}
	if err := tar.Wait(); err != nil {
		return art, fmt.Errorf("extract rootfs: %w", err)
	}

	if r.AgentBin != "" {
		if err := installAgent(rootDir, r.AgentBin); err != nil {
			fmt.Fprintf(r.Log, "guest agent not installed (no shell for this deployment): %v\n", err)
		} else {
			art.Agent = true
		}
	}
	if err := writeInit(rootDir, ic, art.Agent); err != nil {
		return art, err
	}
	art.EnvDrive = true

	size := r.App.Build.RootfsSizeMB
	if size <= 0 {
		used, _ := dirSize(rootDir)
		size = int(used*13/10>>20) + 128
	}
	img := filepath.Join(r.OutDir, "rootfs.ext4")
	os.Remove(img)
	f, err := os.Create(img)
	if err != nil {
		return art, err
	}
	f.Close()
	if err := os.Truncate(img, int64(size)<<20); err != nil {
		return art, err
	}
	if err := runLogged(ctx, r.Log, "", nil, "mkfs.ext4", "-F", "-q", "-L", "rootfs", "-d", rootDir, img); err != nil {
		return art, err
	}
	fmt.Fprintf(r.Log, "rootfs: %d MiB ext4\n", size)
	art.Rootfs = img

	art.Kernel = r.App.Build.KernelOverride
	if art.Kernel == "" {
		art.Kernel = r.Settings.MicroVMKernel
	}
	if art.Kernel == "" || !fileExists(art.Kernel) {
		return art, fmt.Errorf("no Linux kernel for microVMs: set Settings → Build → MicroVM kernel, or install one at <data>/kernels/vmlinux (deploy/install.sh does), got %q", art.Kernel)
	}
	return art, nil
}

// writeInit installs /firestarter-init: it mounts pseudo filesystems, configures the
// network from kernel-provided env vars, and runs the image's entrypoint.
//
// It stays PID 1 and supervises the app instead of exec'ing it, so that a stop
// is a clean shutdown: FireStarter's Ctrl+Alt+Del reaches init as SIGINT
// (kernel.ctrl-alt-del=0; the kernel default is an immediate reboot that
// neither tells the app nor writes back the page cache), init forwards SIGTERM
// to the app, waits for it, syncs the disks and reboots, which ends Firecracker.
func writeInit(root string, ic imageConfig, agent bool) error {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# generated by firestarter\n")
	b.WriteString("mount -t proc proc /proc 2>/dev/null\nmount -t sysfs sys /sys 2>/dev/null\n")
	b.WriteString("mount -t devtmpfs dev /dev 2>/dev/null\nmkdir -p /dev/pts /dev/shm /tmp /run\n")
	b.WriteString("mount -t devpts devpts /dev/pts 2>/dev/null\nmount -t tmpfs tmpfs /dev/shm 2>/dev/null\n")
	b.WriteString("mount -t tmpfs tmpfs /run 2>/dev/null\n")
	// Environment and secrets come from FireStarter's read-only env drive
	// (export lines), not the kernel command line.
	// The shell gives itself a default PATH, so whether the app's environment
	// set PATH is told by comparing with the value before the env drive.
	b.WriteString(`fs_shell_path="$PATH"
if [ -n "$FIRESTARTER_ENV" ] && [ -b "/dev/$FIRESTARTER_ENV" ]; then
  . "/dev/$FIRESTARTER_ENV"
fi
`)
	if ic.User != "" && ic.User != "root" && ic.User != "0" {
		fmt.Fprintf(&b, "FIRESTARTER_VOLUME_OWNER=%s\n", shellQuote(ic.User))
	}
	b.WriteString(`if command -v ip >/dev/null 2>&1 && [ -n "$FIRESTARTER_ADDR" ]; then
  ip link set lo up 2>/dev/null
  ip addr add "$FIRESTARTER_ADDR" dev eth0 2>/dev/null
  ip link set eth0 up
  ip route add default via "$FIRESTARTER_GW" 2>/dev/null
fi
if [ -n "$FIRESTARTER_DNS" ]; then
  : > /etc/resolv.conf
  for ns in $(echo "$FIRESTARTER_DNS" | tr ',' ' '); do echo "nameserver $ns" >> /etc/resolv.conf; done
fi
[ -n "$FIRESTARTER_HOSTNAME" ] && hostname "$FIRESTARTER_HOSTNAME" 2>/dev/null
# Persistent volumes: FIRESTARTER_VOLUMES="vdb:/data:rw;vdc:/cache:ro"
if [ -n "$FIRESTARTER_VOLUMES" ]; then
  for v in $(echo "$FIRESTARTER_VOLUMES" | tr ';' ' '); do
    dev="/dev/${v%%:*}"; rest="${v#*:}"; mnt="${rest%%:*}"; mode="${rest#*:}"
    mkdir -p "$mnt"
    if mount -t ext4 -o "$mode" "$dev" "$mnt"; then
      # Hand a fresh volume to the image's user so non-root apps can write to it.
      if [ -n "$FIRESTARTER_VOLUME_OWNER" ] && [ "$mode" = rw ] && [ "$(ls -A "$mnt")" = "lost+found" ]; then
        chown "$FIRESTARTER_VOLUME_OWNER" "$mnt" 2>/dev/null
      fi
    else
      echo "firestarter-init: failed to mount $dev on $mnt" >&2
    fi
  done
fi
`)
	imagePath := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, kv := range ic.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			imagePath = v
		}
	}
	// The image's PATH (e.g. /opt/java/openjdk/bin:...) unless the app's
	// environment sets one.
	fmt.Fprintf(&b, "[ \"$PATH\" = \"$fs_shell_path\" ] && PATH=%s\nexport PATH\nunset fs_shell_path\n", shellQuote(imagePath))
	for _, kv := range ic.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "PATH" {
			continue
		}
		// Runtime values from the kernel command line win over image defaults.
		fmt.Fprintf(&b, "[ -z \"${%s+x}\" ] && export %s=%s\n", k, k, shellQuote(v))
	}
	b.WriteString("unset FIRESTARTER_ADDR FIRESTARTER_GW FIRESTARTER_DNS FIRESTARTER_HOSTNAME FIRESTARTER_VOLUMES FIRESTARTER_VOLUME_OWNER FIRESTARTER_ENV\n")
	wd := ic.WorkingDir
	if wd == "" {
		wd = "/"
	}
	fmt.Fprintf(&b, "cd %s\n", shellQuote(wd))
	if agent {
		// Shell access from FireStarter (vsock); it inherits the app's
		// environment and working directory.
		b.WriteString("[ -x " + AgentPath + " ] && " + AgentPath + " </dev/null >/dev/console 2>&1 &\n")
	}
	ep := make([]string, 0, len(ic.Entrypoint))
	for _, e := range ic.Entrypoint {
		ep = append(ep, shellQuote(e))
	}
	cmd := make([]string, 0, len(ic.Cmd))
	for _, c := range ic.Cmd {
		cmd = append(cmd, shellQuote(c))
	}
	epStr, cmdStr := strings.Join(ep, " "), strings.Join(cmd, " ")
	// start runs the app in the background (stdin kept: the console).
	start := func(rest string) string {
		line := strings.TrimSpace(epStr + " " + rest)
		if ic.User != "" && ic.User != "root" && ic.User != "0" {
			return fmt.Sprintf("  if command -v su >/dev/null 2>&1; then su -s /bin/sh %s -c %s 0<&0 &\n  else %s 0<&0 &\n  fi",
				shellQuote(strings.Split(ic.User, ":")[0]), shellQuote("exec "+line), line)
		}
		return "  " + line + " 0<&0 &"
	}
	b.WriteString(`echo 0 2>/dev/null >/proc/sys/kernel/ctrl-alt-del
fs_app=""
fs_stop() { [ -n "$fs_app" ] && kill -TERM "$fs_app" 2>/dev/null; }
trap fs_stop INT TERM
`)
	def := "  /bin/sh 0<&0 &"
	if epStr != "" || cmdStr != "" {
		def = start(cmdStr)
	}
	fmt.Fprintf(&b, "if [ $# -gt 0 ]; then\n%s\nelse\n%s\nfi\n", start(`"$@"`), def)
	b.WriteString(`fs_app=$!
# wait returns early when a signal is trapped; keep waiting until the app is gone.
while :; do
  wait "$fs_app"; fs_status=$?
  kill -0 "$fs_app" 2>/dev/null || break
done
trap - INT TERM
echo "firestarter-init: the app exited with status $fs_status"
sync
echo b 2>/dev/null >/proc/sysrq-trigger
exit "$fs_status"
`)
	if !fileExists(filepath.Join(root, "bin", "sh")) && !isLink(filepath.Join(root, "bin", "sh")) {
		return fmt.Errorf("image has no /bin/sh; microVM images need a shell for /firestarter-init (use a unikernel for scratch images)")
	}
	return writeInRoot(root, "firestarter-init", []byte(b.String()), 0o755)
}

func isLink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func dirSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total, err
}

// AgentPath is where the guest agent lives inside microVM root filesystems.
const AgentPath = "/.firestarter/agent"

func installAgent(root, bin string) error {
	data, err := os.ReadFile(bin)
	if err != nil {
		return err
	}
	return writeInRoot(root, strings.TrimPrefix(AgentPath, "/"), data, 0o755)
}

// writeInRoot writes a file into an extracted image root filesystem. The
// image is untrusted and this runs as root on the host: a symlink it planted
// at (or above) rel must not redirect the write to a host file. os.Root
// resolves paths inside root and refuses links that leave it, and whatever
// the image left at rel itself is removed rather than followed.
func writeInRoot(root, rel string, data []byte, perm os.FileMode) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	if dir := path.Dir(rel); dir != "." {
		if err := r.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create /%s in the image: %w", dir, err)
		}
	}
	if err := r.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("replace /%s in the image: %w", rel, err)
	}
	f, err := r.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("write /%s in the image: %w", rel, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return r.Chmod(rel, perm) // the umask may have masked bits
}

// platform maps the build architecture setting to docker's --platform.
func platform(arch string) string {
	switch arch {
	case "x86_64", "amd64":
		return "linux/amd64"
	case "arm64", "aarch64":
		return "linux/arm64"
	}
	return ""
}
