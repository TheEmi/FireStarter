package build

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The build user's workspace is hostile: build outputs come back only as
// regular files inside it.
func TestCopyOutRefusesEscapes(t *testing.T) {
	work := t.TempDir()
	host := t.TempDir()
	secret := filepath.Join(host, "secret.key")
	os.WriteFile(secret, []byte("TOP-SECRET"), 0o600)
	os.MkdirAll(filepath.Join(work, "out"), 0o755)
	os.WriteFile(filepath.Join(work, "out", "kernel"), []byte("ELF"), 0o644)
	os.Symlink(secret, filepath.Join(work, "out", "initrd-link"))
	os.Symlink(host, filepath.Join(work, "hostdir"))
	syscall.Mkfifo(filepath.Join(work, "out", "fifo"), 0o644)
	dst := t.TempDir()

	if err := copyOut(work, filepath.Join(work, "out", "kernel"), filepath.Join(dst, "kernel")); err != nil {
		t.Fatalf("regular output: %v", err)
	}
	for _, p := range []string{
		filepath.Join(work, "out", "initrd-link"),    // symlinked file
		filepath.Join(work, "hostdir", "secret.key"), // symlinked directory
		filepath.Join(work, "out", "fifo"),           // would block
		secret,                                       // outside the workspace
		filepath.Join(work, "..", filepath.Base(host), "secret.key"),
	} {
		out := filepath.Join(dst, "x")
		os.Remove(out)
		if err := copyOut(work, p, out); err == nil {
			t.Errorf("copied %s", p)
		}
		if raw, _ := os.ReadFile(out); bytes.Contains(raw, []byte("TOP-SECRET")) {
			t.Fatalf("host secret leaked through %s", p)
		}
	}
}

func TestStageHandsOverWorkspace(t *testing.T) {
	base := t.TempDir()
	os.Mkdir(filepath.Join(base, "work"), 0o711)
	os.Mkdir(filepath.Join(base, "home"), 0o700)
	sb := &sandbox{uid: os.Getuid(), gid: os.Getgid(), base: base, home: filepath.Join(base, "home")}
	src := filepath.Join(t.TempDir(), "src")
	os.MkdirAll(filepath.Join(src, "app"), 0o755)
	os.WriteFile(filepath.Join(src, "app", "Kraftfile"), []byte("runtime: base:latest\n"), 0o644)
	os.Symlink("/etc/passwd", filepath.Join(src, "app", "link"))

	r, err := sb.stage(Request{SrcDir: src, Tag: "d1", KraftDir: "/ignored"})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.cleanup()
	if r.SrcDir != filepath.Join(base, "work", "build-d1", "src") || r.KraftDir != filepath.Join(base, "home", "kraft") {
		t.Fatalf("staged request: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(r.SrcDir, "app", "Kraftfile")); err != nil {
		t.Fatal("checkout not staged")
	}
	if l, _ := os.Readlink(filepath.Join(r.SrcDir, "app", "link")); l != "/etc/passwd" {
		t.Fatal("symlinks must be kept as links, not followed")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("original checkout left behind")
	}

	// kraft's config is written into the user's home through os.Root: a
	// planted link pointing out of it is refused.
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o644)
	os.MkdirAll(filepath.Join(sb.home, "kraft"), 0o755)
	os.Symlink(filepath.Dir(victim), filepath.Join(sb.home, "kraft", "config"))
	if _, err := kraftGlobal(r, sb); err == nil {
		t.Error("kraft config written through a link out of the home")
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "keep" {
		t.Fatal("victim overwritten")
	}
	os.Remove(filepath.Join(sb.home, "kraft", "config"))
	args, err := kraftGlobal(r, sb)
	if err != nil || !strings.Contains(strings.Join(args, " "), "--config-dir "+filepath.Join(sb.home, "kraft", "config")) {
		t.Fatalf("kraft config: %v %v", args, err)
	}
	sb.cleanup()
	if _, err := os.Stat(sb.work); !os.IsNotExist(err) {
		t.Fatal("workspace not removed")
	}
}

func TestKraftfileSymlinkNotRead(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(t.TempDir(), "shadow")
	os.WriteFile(host, []byte("root:$6$hash"), 0o600)
	os.Symlink(host, filepath.Join(dir, "Kraftfile"))
	if _, err := readKraftfile(dir, ""); err == nil || strings.Contains(err.Error(), "$6$") {
		t.Fatalf("followed a Kraftfile link out of the repository: %v", err)
	}
	if _, err := readKraftfile(dir, "../../shadow"); err == nil {
		t.Fatal("read a Kraftfile outside the repository")
	}
}
