package vmm

// Firecracker's jailer.
//
// A jailed VM's Firecracker process runs in a chroot that contains only its
// own files, as an unprivileged user that no other VM shares, in its own
// cgroup. Escaping the guest then lands in that chroot as that user instead of
// root on the host.
//
// Layout: <BaseDir>/<exec name>/<vm id>/root is the chroot. The kernel, initrd,
// disks and snapshot files are hard links into it (copies for read-only files
// on another filesystem); the API and vsock sockets are created inside it and
// linked from the VM's runtime directory, so the rest of FireStarter keeps
// using <dir>/firecracker.sock and <dir>/v.sock.

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Jail configures the jailer. A nil *Jail runs Firecracker directly.
type Jail struct {
	Bin     string // jailer binary
	BaseDir string // chroot base; must be on the filesystem of the VM disks
	UIDBase int    // VMs run as uid and gid UIDBase+n, n < uidSlots
	Cgroups bool   // CPU, memory and pids limits through cgroup v2
}

const (
	uidSlots     = 60000
	cgroupRoot   = "/sys/fs/cgroup"
	cgroupParent = "firestarter"
	inJailSock   = "/firecracker.sock"
	inJailConfig = "/firecracker.json"
	inJailState  = "/snapshot.state"
	inJailMem    = "/snapshot.mem"
)

// jailed is what a jailed VM keeps to find its files again.
type jailed struct {
	dir  string // <base>/<exec name>/<id>: removed when the VM is gone
	root string // dir/root: the chroot
	uid  int
	cg   string // cgroup directory, "" without cgroups
}

func (m *Manager) SetJail(j *Jail) {
	m.mu.Lock()
	m.jail = j
	m.mu.Unlock()
}

// allocUID picks a uid for the VM: stable for a VM id (so its files keep their
// owner across restarts) unless a running VM already has it.
func (m *Manager) allocUID(base int, id string) int {
	h := fnv.New32a()
	h.Write([]byte(id))
	n := int(h.Sum32() % uidSlots)
	m.mu.Lock()
	defer m.mu.Unlock()
	used := map[int]bool{}
	for _, v := range m.vms {
		if v.jail != nil {
			used[v.jail.uid] = true
		}
	}
	for i := 0; i < uidSlots; i++ {
		uid := base + (n+i)%uidSlots
		if !used[uid] {
			return uid
		}
	}
	return base + n
}

var (
	cgroupOnce sync.Mutex
	cgroupOK   bool
)

// prepareCgroups creates the parent cgroup of all VMs with the cpu, memory
// and pids controllers delegated to its children.
func prepareCgroups() error {
	cgroupOnce.Lock()
	defer cgroupOnce.Unlock()
	if cgroupOK {
		return nil
	}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return errors.New("cgroup v2 is not mounted at /sys/fs/cgroup")
	}
	parent := filepath.Join(cgroupRoot, cgroupParent)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	for _, dir := range []string{cgroupRoot, parent} {
		raw, _ := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
		have := strings.Fields(string(raw))
		for _, c := range []string{"cpu", "memory", "pids"} {
			if !slices.Contains(have, c) {
				if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("+"+c), 0); err != nil {
					return fmt.Errorf("enable the %s controller in %s: %w", c, dir, err)
				}
			}
		}
	}
	cgroupOK = true
	return nil
}

// cgroupArgs are the jailer's resource limits for a VM: its memory plus room
// for Firecracker itself, its vCPUs plus one for the device emulation thread.
func cgroupArgs(s Spec) []string {
	mem := int64(max(16, s.MemoryMB)+128) << 20
	cpus := max(1, s.VCPUs) + 1
	return []string{
		"--cgroup-version", "2", "--parent-cgroup", cgroupParent,
		"--cgroup", "memory.max=" + strconv.FormatInt(mem, 10),
		"--cgroup", fmt.Sprintf("cpu.max=%d 100000", cpus*100000),
		"--cgroup", "pids.max=" + strconv.Itoa(max(1, s.VCPUs)+32),
	}
}

// place makes src available in the chroot as dst. Writable files become the
// VM user's (only they may write them); read-only ones get read permission.
func place(src, dst string, writable bool, uid int) error {
	if src == "" {
		return nil
	}
	os.Remove(dst)
	if fi, err := os.Lstat(src); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	if err := os.Link(src, dst); err != nil {
		if writable {
			return fmt.Errorf("link %s into the jail (the jail directory must be on the same filesystem as the VM disks): %w", src, err)
		}
		if err := copyRegular(src, dst, 0o444); err != nil {
			return err
		}
		return nil
	}
	if writable {
		if err := chown(dst, uid, uid); err != nil {
			return err
		}
		return os.Chmod(dst, 0o600)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return err
	}
	return os.Chmod(dst, fi.Mode().Perm()|0o444)
}

func copyRegular(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// moveFile renames, or copies when src and dst are on different filesystems.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	os.Remove(dst)
	if err := copyRegular(src, dst, 0o600); err != nil {
		return err
	}
	return os.Remove(src)
}

// setTapOwner lets the VM's user open its tap device: Firecracker runs
// without CAP_NET_ADMIN in the jail.
func setTapOwner(name string, uid int) error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		return fmt.Errorf("attach to tap %s: %w", name, err)
	}
	if err := unix.IoctlSetInt(fd, unix.TUNSETOWNER, uid); err != nil {
		return fmt.Errorf("set owner of tap %s: %w", name, err)
	}
	if err := unix.IoctlSetInt(fd, unix.TUNSETGROUP, uid); err != nil {
		return fmt.Errorf("set group of tap %s: %w", name, err)
	}
	return nil
}

// Replaced in tests, which cannot change owners.
var (
	tapOwner = setTapOwner
	chown    = os.Chown
)

// inJail is the spec with every host path replaced by its path in the chroot.
func inJail(s Spec) Spec {
	j := s
	j.Dir = "/" // VsockPath("/") = /v.sock
	if s.Kernel != "" {
		j.Kernel = "/kernel"
	}
	if s.Initrd != "" {
		j.Initrd = "/initrd"
	}
	if s.Rootfs != "" {
		j.Rootfs = "/rootfs"
	}
	j.Volumes = make([]Drive, len(s.Volumes))
	for i, d := range s.Volumes {
		d.Path = "/drive" + strconv.Itoa(i)
		j.Volumes[i] = d
	}
	return j
}

// prepareJail builds the chroot of a VM and returns the jailer command line
// (without the Firecracker arguments) and the jail. cfg, if not nil, is the
// Firecracker configuration (with in-jail paths) to write into it.
func (m *Manager) prepareJail(j *Jail, bin string, s Spec, cfg []byte) ([]string, *jailed, error) {
	jailer, err := exec.LookPath(j.Bin)
	if err != nil {
		return nil, nil, fmt.Errorf("jailer not found (%v): install it next to firecracker, or turn the jailer off in Settings → Security", err)
	}
	fc, err := exec.LookPath(bin)
	if err != nil {
		return nil, nil, fmt.Errorf("firecracker not found: %w", err)
	}
	if fc, err = filepath.Abs(fc); err != nil {
		return nil, nil, err
	}
	if !strings.Contains(filepath.Base(fc), "firecracker") {
		return nil, nil, fmt.Errorf("the jailer only runs binaries named firecracker*, not %s", filepath.Base(fc))
	}
	id := s.vmid()
	jl := &jailed{dir: filepath.Join(j.BaseDir, filepath.Base(fc), id), uid: m.allocUID(j.UIDBase, id)}
	jl.root = filepath.Join(jl.dir, "root")
	if err := os.RemoveAll(jl.dir); err != nil { // a stale jail of a crashed VM
		return nil, nil, err
	}
	if err := os.MkdirAll(jl.root, 0o755); err != nil {
		return nil, nil, err
	}
	os.Chmod(j.BaseDir, 0o700)
	fail := func(err error) ([]string, *jailed, error) {
		os.RemoveAll(jl.dir)
		return nil, nil, err
	}
	js := inJail(s)
	files := []struct {
		src, dst string
		rw       bool
	}{{s.Kernel, js.Kernel, false}, {s.Initrd, js.Initrd, false}, {s.Rootfs, js.Rootfs, true}}
	for i, d := range s.Volumes {
		files = append(files, struct {
			src, dst string
			rw       bool
		}{d.Path, js.Volumes[i].Path, !d.ReadOnly})
	}
	for _, f := range files {
		if f.src == "" {
			continue
		}
		if err := place(f.src, filepath.Join(jl.root, f.dst), f.rw, jl.uid); err != nil {
			return fail(err)
		}
	}
	if cfg != nil {
		p := filepath.Join(jl.root, inJailConfig)
		if err := os.WriteFile(p, cfg, 0o600); err != nil {
			return fail(err)
		}
		if err := chown(p, jl.uid, jl.uid); err != nil {
			return fail(err)
		}
	}
	if s.Tap != "" {
		if err := tapOwner(s.Tap, jl.uid); err != nil {
			return fail(err)
		}
	}
	// The rest of FireStarter finds the sockets in the runtime directory.
	for _, name := range []string{"firecracker.sock", "v.sock"} {
		link := filepath.Join(s.Dir, name)
		os.Remove(link)
		if err := os.Symlink(filepath.Join(jl.root, name), link); err != nil {
			return fail(err)
		}
	}
	args := []string{jailer, "--id", id, "--exec-file", fc, "--uid", strconv.Itoa(jl.uid), "--gid", strconv.Itoa(jl.uid),
		"--chroot-base-dir", j.BaseDir}
	if j.Cgroups {
		if err := prepareCgroups(); err != nil {
			return fail(fmt.Errorf("cgroups for the jailer: %w (or turn VM resource limits off in Settings → Security)", err))
		}
		args = append(args, cgroupArgs(s)...)
		jl.cg = filepath.Join(cgroupRoot, cgroupParent, id)
	}
	return args, jl, nil
}

// cleanup removes a jail once its VM is gone. Hard links only: the VM's disks
// stay where they are.
func (jl *jailed) cleanup() {
	os.RemoveAll(jl.dir)
	if jl.cg != "" {
		go func() { // the cgroup can only go once the kernel has moved the process out
			for i := 0; i < 20; i++ {
				if err := syscall.Rmdir(jl.cg); err == nil || errors.Is(err, os.ErrNotExist) {
					return
				}
				time.Sleep(250 * time.Millisecond)
			}
		}()
	}
}

// findJail recovers the jail of a VM started by an earlier FireStarter process
// from the socket link in its runtime directory.
func findJail(dir string) *jailed {
	target, err := os.Readlink(filepath.Join(dir, "firecracker.sock"))
	if err != nil {
		return nil
	}
	root := filepath.Dir(target)
	jl := &jailed{root: root, dir: filepath.Dir(root)}
	if fi, err := os.Stat(filepath.Join(root, inJailConfig)); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			jl.uid = int(st.Uid)
		}
	}
	if cg := filepath.Join(cgroupRoot, cgroupParent, filepath.Base(jl.dir)); dirExists(cg) {
		jl.cg = cg
	}
	return jl
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
