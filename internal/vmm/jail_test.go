package vmm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeJailer stands in for Firecracker's jailer: it checks the chroot exists,
// logs its arguments and becomes the fake firecracker with paths resolved in
// the chroot (it cannot really chroot or change user without root).
func fakeJailer() {
	args := os.Args[1:]
	sep := slices.Index(args, "--")
	flags := map[string]string{}
	for i := 0; i+1 < sep; i += 2 {
		flags[args[i]] = args[i+1]
	}
	root := filepath.Join(flags["--chroot-base-dir"], filepath.Base(flags["--exec-file"]), flags["--id"], "root")
	logf, _ := os.OpenFile(os.Getenv("FAKE_FIRECRACKER"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	logf.WriteString("jailer " + strings.Join(args, " ") + "\n")
	logf.Close()
	if _, err := os.Stat(root); err != nil {
		os.Exit(3)
	}
	env := append(os.Environ(), "FAKE_ROOT="+root)
	syscall.Exec(flags["--exec-file"], append([]string{"firecracker", "--id", flags["--id"]}, args[sep+1:]...), env)
	os.Exit(4)
}

func TestJailedLifecycle(t *testing.T) {
	m, logPath, _ := fakeManager(t, "")
	bin := t.TempDir()
	// The jailer only accepts binaries named firecracker*; both are this test.
	for _, n := range []string{"firecracker", "jailer"} {
		if err := os.Symlink(os.Args[0], filepath.Join(bin, n)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_JAILER", "1")
	m.SetBinary(filepath.Join(bin, "firecracker"))
	base := filepath.Join(t.TempDir(), "jail")
	m.SetJail(&Jail{Bin: filepath.Join(bin, "jailer"), BaseDir: base, UIDBase: 900000})
	var taps []string
	var owned []string
	tapOwner = func(name string, uid int) error { taps = append(taps, name); return nil }
	chown = func(p string, uid, gid int) error { owned = append(owned, filepath.Base(p)); return nil }
	defer func() { tapOwner, chown = setTapOwner, os.Chown }()

	data := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(data, name)
		os.WriteFile(p, []byte(name), 0o600)
		return p
	}
	s := Spec{AppID: "a1", Kernel: write("vmlinux"), Rootfs: write("rootfs.ext4"), Tap: "fs-a1", MAC: "02:00:00:00:00:01",
		Dir: filepath.Join(data, "run"), Vsock: true, Jailed: true, MemoryMB: 128,
		Volumes: []Drive{{ID: "data", Path: write("data.img")}, {ID: "env", Path: write("env.img"), ReadOnly: true}}}
	if _, err := m.Start(s); err != nil {
		t.Fatalf("start: %v\n%s", err, readLog(t, logPath))
	}
	root := filepath.Join(base, "firecracker", "firestarter-a1", "root")
	log := readLog(t, logPath)
	for _, want := range []string{"--id firestarter-a1", "--uid 9", "--chroot-base-dir " + base, "-- --api-sock /firecracker.sock --config-file /firecracker.json",
		`"kernel_image_path": "/kernel"`, `"path_on_host": "/rootfs"`, `"path_on_host": "/drive0"`, `"path_on_host": "/drive1"`, `"uds_path": "/v.sock"`} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in\n%s", want, log)
		}
	}
	if strings.Contains(log, data) {
		t.Errorf("host paths leaked into the jailed config:\n%s", log)
	}
	for _, f := range [][2]string{{s.Kernel, "kernel"}, {s.Rootfs, "rootfs"}, {s.Volumes[0].Path, "drive0"}, {s.Volumes[1].Path, "drive1"}} {
		a, _ := os.Stat(f[0])
		b, err := os.Stat(filepath.Join(root, f[1]))
		if err != nil || !os.SameFile(a, b) {
			t.Errorf("%s is not a hard link of %s in the jail (%v)", f[1], f[0], err)
		}
	}
	// Writable disks and the config belong to the VM's user; read-only ones do not.
	slices.Sort(owned)
	if want := []string{"drive0", "firecracker.json", "rootfs"}; !slices.Equal(owned, want) {
		t.Errorf("chowned %v, want %v", owned, want)
	}
	if !slices.Equal(taps, []string{"fs-a1"}) {
		t.Errorf("tap owner set for %v", taps)
	}
	// The API is reached through the link in the runtime directory.
	if err := m.Pause("a1"); err != nil {
		t.Fatalf("pause through the socket link: %v", err)
	}

	snap := t.TempDir()
	state, mem := filepath.Join(snap, "state"), filepath.Join(snap, "mem")
	if err := m.Snapshot("a1", state, mem); err != nil {
		t.Fatalf("snapshot: %v\n%s", err, readLog(t, logPath))
	}
	if raw, _ := os.ReadFile(mem); string(raw) != "mem" {
		t.Fatal("memory file was not moved out of the jail")
	}
	if !strings.Contains(readLog(t, logPath), `"snapshot_path":"/snapshot.state"`) {
		t.Error("snapshot not written to an in-jail path")
	}
	waitGone(t, filepath.Dir(root))

	if _, err := m.Restore(s, state, mem); err != nil {
		t.Fatalf("restore: %v\n%s", err, readLog(t, logPath))
	}
	if !strings.Contains(readLog(t, logPath), "snapshot in jail: true") {
		t.Errorf("snapshot not placed in the jail:\n%s", readLog(t, logPath))
	}
	if err := m.Stop("a1", 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	waitGone(t, filepath.Dir(root))
	if _, err := os.Stat(s.Rootfs); err != nil {
		t.Fatal("removing the jail removed the VM's disk")
	}
}

func waitGone(t *testing.T, p string) {
	t.Helper()
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("%s was not removed", p)
}

func TestJailRefusesSymlinkedDisks(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.key")
	os.WriteFile(secret, []byte("k"), 0o600)
	link := filepath.Join(dir, "rootfs")
	os.Symlink(secret, link)
	if err := place(link, filepath.Join(dir, "in-jail"), true, 900000); err == nil {
		t.Fatal("a symlinked disk was placed into the jail")
	}
}

func TestCgroupLimits(t *testing.T) {
	got := strings.Join(cgroupArgs(Spec{VCPUs: 2, MemoryMB: 512}), " ")
	for _, want := range []string{"--cgroup-version 2", "--parent-cgroup firestarter", "memory.max=671088640", "cpu.max=300000 100000", "pids.max=34"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestInJailConfigPaths(t *testing.T) {
	m := New("firecracker", nil)
	raw, _ := json.Marshal(m.config(inJail(Spec{Kernel: "/data/k", Initrd: "/data/i", Rootfs: "/data/r", Vsock: true, Dir: "/data/run"})))
	for _, want := range []string{`"kernel_image_path":"/kernel"`, `"initrd_path":"/initrd"`, `"path_on_host":"/rootfs"`, `"uds_path":"/v.sock"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
}
