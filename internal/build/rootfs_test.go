package build

import (
	"os"
	"path/filepath"
	"testing"
)

// An image can plant symlinks where FireStarter writes its init and guest
// agent. Those writes run as root on the host and must stay inside the
// extracted root filesystem.
func TestImageSymlinksCannotRedirectWrites(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	os.WriteFile(victim, []byte("original"), 0o644)
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	os.WriteFile(filepath.Join(root, "bin", "sh"), nil, 0o755)
	os.Symlink(victim, filepath.Join(root, "firestarter-init")) // absolute link to a host file
	os.Symlink(outside, filepath.Join(root, ".firestarter"))    // directory link out of the root
	bin := filepath.Join(t.TempDir(), "agent")
	os.WriteFile(bin, []byte("AGENT"), 0o755)

	if err := writeInit(root, imageConfig{}, true); err != nil {
		t.Fatalf("writeInit: %v", err)
	}
	if err := installAgent(root, bin); err == nil {
		t.Fatal("installAgent followed a directory symlink out of the root")
	}
	if got, _ := os.ReadFile(victim); string(got) != "original" {
		t.Fatalf("host file overwritten: %q", got)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Fatalf("files written outside the root: %d", len(entries)-1)
	}
	fi, err := os.Lstat(filepath.Join(root, "firestarter-init"))
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 {
		t.Fatalf("init in the root: %v %v", fi, err)
	}
}

func TestInstallAgentNormalAndInRootLinks(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent")
	os.WriteFile(bin, []byte("AGENT"), 0o755)

	// A plain image.
	root := t.TempDir()
	if err := installAgent(root, bin); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, ".firestarter", "agent")); string(got) != "AGENT" {
		t.Fatalf("agent: %q", got)
	}

	// A relative link that stays inside the image is fine.
	root = t.TempDir()
	os.MkdirAll(filepath.Join(root, "opt", "fs"), 0o755)
	os.Symlink("opt/fs", filepath.Join(root, ".firestarter"))
	if err := installAgent(root, bin); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "opt", "fs", "agent")); string(got) != "AGENT" {
		t.Fatalf("agent through in-root link: %q", got)
	}
}

func TestRepositorySymlinksCannotReadHostFiles(t *testing.T) {
	src, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.key")
	os.WriteFile(secret, []byte("KEY"), 0o600)

	// A build output that is a link to a host file is not copied.
	os.Symlink(secret, filepath.Join(src, "initramfs-x"))
	if err := copyFile(filepath.Join(src, "initramfs-x"), filepath.Join(t.TempDir(), "initrd")); err == nil {
		t.Fatal("copyFile followed a symlink")
	}

	// A context directory that is a link out of the checkout is refused;
	// one that stays inside is resolved.
	os.Symlink(outside, filepath.Join(src, "app"))
	os.MkdirAll(filepath.Join(src, "real"), 0o755)
	os.Symlink("real", filepath.Join(src, "inner"))
	r := Request{SrcDir: src}
	r.App.Build.ContextDir = "app"
	if _, err := contextDir(r); err == nil {
		t.Fatal("contextDir allowed a link out of the repository")
	}
	r.App.Build.ContextDir = "../../inner"
	got, err := contextDir(r)
	want, _ := filepath.EvalSymlinks(filepath.Join(src, "real"))
	if err != nil || got != want {
		t.Fatalf("in-repo link: %q %v", got, err)
	}
}
