package vmm

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// When FAKE_FIRECRACKER is set, the test binary acts as firecracker: it serves
// the API on --api-sock, logs every request to $FAKE_FIRECRACKER and
// implements just enough of the snapshot endpoints.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_JAILER") != "" && filepath.Base(os.Args[0]) == "jailer" {
		fakeJailer()
		return
	}
	if logPath := os.Getenv("FAKE_FIRECRACKER"); logPath != "" {
		fakeFirecracker(logPath)
		return
	}
	os.Exit(m.Run())
}

func fakeFirecracker(logPath string) {
	fs := flag.NewFlagSet("firecracker", flag.ExitOnError)
	sock := fs.String("api-sock", "", "")
	fs.String("id", "", "")
	cfg := fs.String("config-file", "", "")
	fs.Parse(os.Args[1:])
	logf, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	var mu sync.Mutex
	logLine := func(format string, a ...any) {
		mu.Lock()
		fmt.Fprintf(logf, format+"\n", a...)
		mu.Unlock()
	}
	logLine("start config=%v", *cfg != "")
	root := os.Getenv("FAKE_ROOT") // set by the fake jailer: paths are in the chroot
	if root != "" && *cfg != "" {
		raw, err := os.ReadFile(root + *cfg)
		logLine("jailed config %s err=%v", raw, err)
	}
	ln, err := net.Listen("unix", root+*sock)
	if err != nil {
		os.Exit(1)
	}
	fail := os.Getenv("FAKE_FAIL")
	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		logLine("%s %s %s", r.Method, r.URL.Path, raw)
		if fail != "" && r.URL.Path == fail {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"fault_message":"injected failure"}`)
			return
		}
		if r.URL.Path == "/snapshot/create" {
			os.WriteFile(root+body["snapshot_path"].(string), []byte("state"), 0o600)
			os.WriteFile(root+body["mem_file_path"].(string), []byte("mem"), 0o600)
		}
		if r.URL.Path == "/snapshot/load" && root != "" {
			_, err := os.Stat(root + body["snapshot_path"].(string))
			logLine("snapshot in jail: %v", err == nil)
		}
		w.WriteHeader(204)
	}))
}

func fakeManager(t *testing.T, fail string) (*Manager, string, chan string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "api.log")
	t.Setenv("FAKE_FIRECRACKER", logPath)
	t.Setenv("FAKE_FAIL", fail)
	exits := make(chan string, 4)
	m := New(os.Args[0], func(appID string, pid int, err error) { exits <- appID })
	return m, logPath, exits
}

func readLog(t *testing.T, p string) string {
	raw, _ := os.ReadFile(p)
	return string(raw)
}

func TestSnapshotRestoreAPI(t *testing.T) {
	m, logPath, exits := fakeManager(t, "")
	dir := t.TempDir()
	spec := Spec{AppID: "a1", Kernel: "/k", VCPUs: 1, MemoryMB: 64, Dir: dir}
	pid, err := m.Start(spec)
	if err != nil || pid == 0 {
		t.Fatalf("start: %d %v", pid, err)
	}
	state, mem := filepath.Join(dir, "s.state"), filepath.Join(dir, "s.mem")
	if err := m.Snapshot("a1", state, mem); err != nil {
		t.Fatal(err)
	}
	if m.PID("a1") != 0 {
		t.Fatal("process still registered after snapshot")
	}
	if _, err := os.Stat(mem); err != nil {
		t.Fatal("memory file not written")
	}
	pid2, err := m.Restore(spec, state, mem)
	if err != nil || pid2 == 0 || pid2 == pid {
		t.Fatalf("restore: %d %v", pid2, err)
	}
	m.Stop("a1", 200*time.Millisecond)

	log := readLog(t, logPath)
	want := []string{
		"start config=true",
		`PATCH /vm {"state":"Paused"}`,
		`PUT /snapshot/create {"mem_file_path":"` + mem + `","snapshot_path":"` + state + `","snapshot_type":"Full"}`,
		"start config=false",
		`PUT /snapshot/load {"mem_backend":{"backend_path":"` + mem + `","backend_type":"File"},"resume_vm":true,"snapshot_path":"` + state + `"}`,
	}
	last := 0
	for _, w := range want {
		i := strings.Index(log[last:], w)
		if i < 0 {
			t.Fatalf("missing or out of order: %s\nlog:\n%s", w, log)
		}
		last += i + len(w)
	}
	select {
	case id := <-exits:
		t.Fatalf("expected exits were reported as crashes (%s)", id)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestSnapshotFailureResumes(t *testing.T) {
	m, logPath, _ := fakeManager(t, "/snapshot/create")
	dir := t.TempDir()
	if _, err := m.Start(Spec{AppID: "a1", Dir: dir}); err != nil {
		t.Fatal(err)
	}
	err := m.Snapshot("a1", filepath.Join(dir, "s"), filepath.Join(dir, "m"))
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("got %v", err)
	}
	if m.PID("a1") == 0 {
		t.Fatal("VM was killed although the snapshot failed")
	}
	if !strings.Contains(readLog(t, logPath), `PATCH /vm {"state":"Resumed"}`) {
		t.Fatal("VM was not resumed after the failed snapshot")
	}
	m.Stop("a1", 200*time.Millisecond)
}

func TestRestoreLoadFailure(t *testing.T) {
	m, _, exits := fakeManager(t, "/snapshot/load")
	_, err := m.Restore(Spec{AppID: "a1", Dir: t.TempDir()}, "/x.state", "/x.mem")
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("got %v", err)
	}
	if m.PID("a1") != 0 {
		t.Fatal("failed restore left a process behind")
	}
	select {
	case <-exits:
		t.Fatal("failed restore reported as a crash")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestBalloonConfig(t *testing.T) {
	m := New("firecracker", nil)
	if _, ok := m.config(Spec{Rootfs: "/r"})["balloon"]; ok {
		t.Fatal("balloon configured without Spec.Balloon")
	}
	b, ok := m.config(Spec{Rootfs: "/r", Balloon: true})["balloon"].(map[string]any)
	if !ok {
		t.Fatal("no balloon in config")
	}
	if b["amount_mib"] != 0 || b["free_page_reporting"] != true || b["deflate_on_oom"] != true {
		t.Fatalf("balloon config = %v", b)
	}
}

func TestKeysAndRekey(t *testing.T) {
	m, _, exits := fakeManager(t, "")
	dir := t.TempDir()
	old := Spec{AppID: "app1", Dir: filepath.Join(dir, "run")}
	next := Spec{AppID: "app1", Key: "app1~next", VMID: "firestarter-app1-b", Dir: filepath.Join(dir, "run-b"), Vsock: true}
	pidOld, err := m.Start(old)
	if err != nil {
		t.Fatal(err)
	}
	pidNew, err := m.Start(next)
	if err != nil {
		t.Fatal(err)
	}
	if m.PID("app1") != pidOld || m.PID("app1~next") != pidNew {
		t.Fatalf("pids %d %d", m.PID("app1"), m.PID("app1~next"))
	}
	if !processMatches(pidNew, "firestarter-app1-b") {
		t.Fatal("second slot runs with the wrong --id")
	}
	cfg, _ := os.ReadFile(filepath.Join(next.Dir, "firecracker.json"))
	if !strings.Contains(string(cfg), `"uds_path": "`+VsockPath(next.Dir)+`"`) || !strings.Contains(string(cfg), `"guest_cid": 3`) {
		t.Fatalf("vsock config missing:\n%s", cfg)
	}
	if err := m.Rekey("app1~next", "app1"); err == nil {
		t.Fatal("rekey onto a running VM must fail")
	}
	if err := m.Stop("app1", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.Rekey("app1~next", "app1"); err != nil {
		t.Fatal(err)
	}
	if m.PID("app1") != pidNew || m.PID("app1~next") != 0 {
		t.Fatal("rekey did not move the VM")
	}
	// An unexpected exit after the rekey is reported under the new key.
	syscall.Kill(pidNew, syscall.SIGKILL)
	select {
	case id := <-exits:
		if id != "app1" {
			t.Fatalf("exit reported for %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit reported")
	}
	// Reattach recognises the second slot's id.
	p2, err := m.Start(next)
	if err != nil {
		t.Fatal(err)
	}
	m2 := New(os.Args[0], nil)
	if !m2.Reattach("app1", p2, next.Dir) || m2.PID("app1") != p2 {
		t.Fatal("reattach to slot b failed")
	}
	m.Kill("app1~next")
}
