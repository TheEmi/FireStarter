package build

// Unprivileged kraft builds.
//
// Building a unikernel from source runs the repository's Makefiles and build
// scripts on the host. With Request.BuildUser set, kraft runs as that user
// instead of as root, so whoever can push to a deploy branch gets that user's
// rights, not root's.
//
// The build user's passwd home (B) belongs to root:
//
//	B/home        the user's HOME and kraft cache (the user's)
//	B/work        root's; one workspace per build
//	B/work/<tag>  prepared by root, then handed to the user
//
// Root and the build user both touch workspaces, so every step is ordered to
// be safe against the build user swapping files for symlinks (a leftover
// process of an earlier build may be running):
//   - a workspace is prepared while it is root-only, in a directory the user
//     cannot rename entries in, and handed over only once it is complete;
//   - root writes into the build user's directories only through os.Root,
//     which refuses paths that leave the directory;
//   - build outputs are read back through os.Root as well, so a symlink cannot
//     turn a host file (the secret key, say) into the VM's initrd.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

type sandbox struct {
	uid, gid int
	base     string // B: root's
	home     string // B/home: the user's
	work     string // this build's workspace: B/work/<tag>
}

func newSandbox(r Request) (*sandbox, error) {
	u, err := user.Lookup(r.BuildUser)
	if err != nil {
		return nil, fmt.Errorf("build user %q: %v. Create it (useradd --system --create-home --home-dir /var/lib/firestarter-build %s) or clear Settings → Security → Build user to build as root", r.BuildUser, err, r.BuildUser)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil || uid == 0 {
		return nil, fmt.Errorf("build user %q must be an unprivileged user", r.BuildUser)
	}
	sb := &sandbox{uid: uid, gid: gid, base: u.HomeDir}
	fi, err := os.Lstat(sb.base)
	if err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("home directory %s of build user %s is missing", sb.base, r.BuildUser)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 || fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("home directory %s of build user %s must belong to root and not be writable by others (chown root:root %s; chmod 755 %s)", sb.base, r.BuildUser, sb.base, sb.base)
	}
	// Own subdirectories, created on first use.
	for _, d := range []struct {
		name     string
		uid, gid int
		perm     os.FileMode
	}{{"home", uid, gid, 0o700}, {"work", 0, 0, 0o711}} {
		p := filepath.Join(sb.base, d.name)
		if err := os.Mkdir(p, d.perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("%s must be a directory", p)
		}
		if err := os.Lchown(p, d.uid, d.gid); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, d.perm); err != nil {
			return nil, err
		}
	}
	sb.home = filepath.Join(sb.base, "home")
	return sb, nil
}

// stage moves the checkout into a fresh workspace owned by the build user and
// returns the request rewritten to use it.
func (sb *sandbox) stage(r Request) (Request, error) {
	sb.work = filepath.Join(sb.base, "work", "build-"+r.Tag)
	if err := os.RemoveAll(sb.work); err != nil {
		return r, err
	}
	if err := os.Mkdir(sb.work, 0o700); err != nil { // root's until handed over
		return r, err
	}
	if err := moveTree(r.SrcDir, filepath.Join(sb.work, "src")); err != nil {
		return r, fmt.Errorf("stage the checkout: %w", err)
	}
	if err := os.Mkdir(filepath.Join(sb.work, "out"), 0o755); err != nil {
		return r, err
	}
	if err := chownTree(sb.work, sb.uid, sb.gid); err != nil { // the workspace itself last
		return r, err
	}
	r.SrcDir = filepath.Join(sb.work, "src")
	r.KraftDir = filepath.Join(sb.home, "kraft")
	return r, nil
}

func (sb *sandbox) cleanup() {
	if sb.work != "" {
		os.RemoveAll(sb.work) // does not follow symlinks
	}
}

// cmd prepares a command to run as the build user with a clean environment:
// root's (which may hold credentials) is not passed on.
func (sb *sandbox) cmd(cmd *exec.Cmd, extraEnv []string) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(sb.uid), Gid: uint32(sb.gid), Groups: []uint32{}}, Setpgid: true}
	env := []string{"HOME=" + sb.home, "USER=nobody", "LANG=C.UTF-8", "PATH=" + os.Getenv("PATH")}
	cmd.Env = append(env, extraEnv...)
}

// copyOut copies a build output from the workspace to dst (root's), refusing
// any path that leaves the workspace and anything but a regular file.
func copyOut(base, p, dst string) error {
	rel, err := filepath.Rel(base, p)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is outside the build workspace", p)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	in, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("read build output %s: %w", rel, err)
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("build output %s is not a regular file", rel)
	}
	os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// chownTree hands a directory tree to the build user, the top directory last:
// until then the tree is root-only, so no path can change under the walk.
func chownTree(dir string, uid, gid int) error {
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		return os.Lchown(p, uid, gid)
	})
	if err != nil {
		return err
	}
	return os.Lchown(dir, uid, gid)
}

func moveTree(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyTree(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

// copyTree copies a tree preserving symlinks as symlinks (never following them).
func copyTree(src, dst string) error {
	out, err := exec.Command("cp", "-a", "--no-dereference", "--", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("copy %s: %v: %s", src, err, out)
	}
	return nil
}
