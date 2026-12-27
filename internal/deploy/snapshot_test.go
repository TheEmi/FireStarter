package deploy

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

// snapRig fakes Firecracker for the suspend/resume logic: snapshots are
// small files, restores and boots just mark the VM as running.
type snapRig struct {
	m        *Manager
	app      store.App
	mu       sync.Mutex
	running  bool
	boots    int
	restores int
	stops    int
	restored [2]string // state, mem of the last restore
	failLoad error
	guest    net.Listener // the "guest" port; nil = nothing answers
}

func newSnapRig(t *testing.T) *snapRig {
	m := testManager(t)
	r := &snapRig{m: m}
	app := store.App{ID: store.NewID(), Name: "snappy", Kind: store.KindMicroVM, Desired: "running",
		Runtime: store.RuntimeConfig{VCPUs: 1, MemoryMB: 128, Scale: store.ScaleConfig{ToZero: true, WakeTimeoutSec: 1}},
		Net:     store.NetConfig{IP: "127.0.0.1", MAC: "06:00:7f:00:00:01"}}
	d := mkDep(t, m, app.ID, 1, store.DepRunning)
	app.ActiveDeployment = d.ID
	m.Store.PutApp(app)
	r.app = app

	m.versionFn = func() string { return "Firecracker v1.18.0" }
	m.createTap = func(string, store.NetworkSettings) error { return nil }
	m.pid = func(string) int {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.running {
			return 4242
		}
		return 0
	}
	m.bootFn = func(id string) error { // what bootLocked records, without a VM
		a, _ := m.Store.App(id)
		spec, err := m.vmSpec(a)
		if err != nil {
			return err
		}
		m.discardSnapshot(id)
		m.saveBootHash(id, m.specHash(spec))
		r.mu.Lock()
		r.running, r.boots = true, r.boots+1
		r.mu.Unlock()
		return nil
	}
	m.stopFn = func(string) error {
		r.mu.Lock()
		r.running, r.stops = false, r.stops+1
		r.mu.Unlock()
		return nil
	}
	m.snapshotVM = func(id, state, mem string) error {
		os.WriteFile(state, []byte("state"), 0o600)
		os.WriteFile(mem, make([]byte, 4096), 0o600)
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
		return nil
	}
	m.restoreVM = func(s vmm.Spec, state, mem string) (int, error) {
		if r.failLoad != nil {
			return 0, r.failLoad
		}
		r.mu.Lock()
		r.running, r.restores, r.restored = true, r.restores+1, [2]string{state, mem}
		r.mu.Unlock()
		return 4242, nil
	}
	return r
}

// serve makes the guest port answer, and points the app's proxy port at it.
func (r *snapRig) serve(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	r.m.Store.UpdateApp(r.app.ID, func(a *store.App) { a.Net.ProxyPort = port })
	r.guest = ln
}

func (r *snapRig) bootAndSleep(t *testing.T) {
	t.Helper()
	if err := r.m.bootFn(r.app.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Sleep(r.app.ID, false); err != nil {
		t.Fatal(err)
	}
}

func TestSuspendResume(t *testing.T) {
	r := newSnapRig(t)
	r.serve(t)
	m, id := r.m, r.app.ID
	r.bootAndSleep(t)

	meta, ok := m.readSnapshot(id)
	if !ok || meta.Consumed || r.stops != 0 {
		t.Fatalf("after sleep: meta=%+v ok=%v stops=%d", meta, ok, r.stops)
	}
	a, _ := m.Store.App(id)
	if !a.Sleeping || a.PID != 0 {
		t.Fatalf("app after suspend: sleeping=%v pid=%d", a.Sleeping, a.PID)
	}
	if st := m.Status(a); st.State != "sleeping" || st.Scale.Snapshot == nil || st.Scale.Mode != "suspend" {
		t.Fatalf("status %+v", st.Scale)
	}

	state, mem := m.snapFiles(id, meta.Gen)
	if err := m.Wake(t.Context(), id, a.Net.ProxyPort); err != nil {
		t.Fatal(err)
	}
	if r.restores != 1 || r.boots != 1 || r.restored != [2]string{state, mem} {
		t.Fatalf("restores=%d boots=%d restored=%v", r.restores, r.boots, r.restored)
	}
	if meta, _ := m.readSnapshot(id); !meta.Consumed {
		t.Fatal("snapshot not marked consumed after resume")
	}
	a, _ = m.Store.App(id)
	if st := m.Status(a); st.Scale.WakeKind != "resume" || a.Sleeping {
		t.Fatalf("after wake: kind=%q sleeping=%v", st.Scale.WakeKind, a.Sleeping)
	}

	// The next sleep writes a new generation and drops the consumed one.
	if err := m.Sleep(id, false); err != nil {
		t.Fatal(err)
	}
	meta2, _ := m.readSnapshot(id)
	if meta2.Gen == meta.Gen || meta2.Consumed || exists(state) || exists(mem) {
		t.Fatalf("second sleep: gen %s→%s consumed=%v old files left=%v", meta.Gen, meta2.Gen, meta2.Consumed, exists(mem))
	}

	// A consumed snapshot is never resumed twice: after a resume and a crash
	// the restart policy cold-boots, which discards it.
	m.Wake(t.Context(), id, 0)
	r.mu.Lock()
	r.running = false
	r.mu.Unlock()
	m.Store.UpdateApp(id, func(a *store.App) { a.Sleeping = true }) // pretend it went to sleep uncleanly
	if kind, err := m.resumeLocked(id); err != nil || kind != "boot" {
		t.Fatalf("resume of a consumed snapshot: %q %v", kind, err)
	}
}

func TestResumeFallbacks(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(r *snapRig)
		note   string
	}{
		{"config changed", func(r *snapRig) {
			r.m.Store.UpdateApp(r.app.ID, func(a *store.App) { a.Runtime.MemoryMB = 256 })
		}, "configuration"},
		{"env changed", func(r *snapRig) {
			r.m.Store.UpdateApp(r.app.ID, func(a *store.App) { a.Runtime.Env = map[string]string{"A": "1"} })
		}, "configuration"},
		{"firecracker upgraded", func(r *snapRig) {
			r.m.versionFn = func() string { return "Firecracker v1.19.0" }
		}, "Firecracker version"},
		{"load fails", func(r *snapRig) { r.failLoad = errors.New("load snapshot: bad magic") }, "bad magic"},
		{"guest silent", func(r *snapRig) { r.guest.Close() }, "did not answer"},
		{"files missing", func(r *snapRig) {
			meta, _ := r.m.readSnapshot(r.app.ID)
			_, mem := r.m.snapFiles(r.app.ID, meta.Gen)
			os.Remove(mem)
		}, "missing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newSnapRig(t)
			r.serve(t)
			r.bootAndSleep(t)
			c.mutate(r)
			kind, err := r.m.resumeLocked(r.app.ID)
			if err != nil || kind != "boot" {
				t.Fatalf("got %q %v, want a cold boot", kind, err)
			}
			if r.boots != 2 {
				t.Fatalf("boots=%d", r.boots)
			}
			if _, ok := r.m.readSnapshot(r.app.ID); ok {
				t.Fatal("unusable snapshot was kept")
			}
			a, _ := r.m.Store.App(r.app.ID)
			if note := r.m.Status(a).Scale.SnapshotNote; !strings.Contains(note, c.note) {
				t.Fatalf("note %q does not mention %q", note, c.note)
			}
		})
	}
}

func TestSuspendFallsBackToStop(t *testing.T) {
	t.Run("stop mode", func(t *testing.T) {
		r := newSnapRig(t)
		r.serve(t)
		r.m.Store.UpdateApp(r.app.ID, func(a *store.App) { a.Runtime.Scale.Mode = "stop" })
		r.bootAndSleep(t)
		if _, ok := r.m.readSnapshot(r.app.ID); ok || r.stops != 1 {
			t.Fatalf("stop mode: snapshot=%v stops=%d", ok, r.stops)
		}
	})
	t.Run("unknown boot", func(t *testing.T) {
		r := newSnapRig(t)
		r.serve(t)
		r.bootAndSleep(t)
		r.m.Wake(t.Context(), r.app.ID, 0)
		os.Remove(r.m.bootHashPath(r.app.ID)) // e.g. reattached from an older version
		if err := r.m.Sleep(r.app.ID, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.m.readSnapshot(r.app.ID); ok || r.stops != 1 {
			t.Fatalf("snapshot=%v stops=%d", ok, r.stops)
		}
	})
	t.Run("snapshot fails", func(t *testing.T) {
		r := newSnapRig(t)
		r.m.snapshotVM = func(id, state, mem string) error {
			os.WriteFile(mem, []byte("partial"), 0o600)
			return errors.New("create snapshot: no space")
		}
		r.bootAndSleep(t)
		left, _ := filepath.Glob(filepath.Join(r.m.SnapshotDir(r.app.ID), "*"))
		if r.stops != 1 || len(left) != 0 {
			t.Fatalf("stops=%d leftover=%v", r.stops, left)
		}
	})
	t.Run("explicit stop discards", func(t *testing.T) {
		r := newSnapRig(t)
		r.bootAndSleep(t)
		r.m.Stop(r.app.ID)
		if _, ok := r.m.readSnapshot(r.app.ID); ok {
			t.Fatal("snapshot survived Stop")
		}
	})
}

func TestBalloonSpec(t *testing.T) {
	r := newSnapRig(t)
	m := r.m
	spec := func(kind store.AppKind, on bool) vmm.Spec {
		a := r.app
		a.Kind, a.Runtime.Balloon = kind, on
		s, err := m.vmSpec(a)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	off, on := spec(store.KindMicroVM, false), spec(store.KindMicroVM, true)
	if off.Balloon || !on.Balloon {
		t.Fatalf("microvm balloon: off=%v on=%v", off.Balloon, on.Balloon)
	}
	if spec(store.KindUnikernel, true).Balloon {
		t.Fatal("unikernels get no balloon: Unikraft has no driver for it")
	}
	if m.specHash(off) == m.specHash(on) {
		t.Fatal("turning the balloon on must invalidate snapshots")
	}
}
