package deploy

import (
	"bufio"
	"bytes"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

// fakeGuest answers every connection on addr with its name.
func fakeGuest(t *testing.T, addr, name string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte(name + "\n"))
			c.Close()
		}
	}()
	return ln
}

type zdRig struct {
	m        *Manager
	app      store.App
	newDep   store.Deployment
	port     int
	mu       sync.Mutex
	vms      map[string]net.Listener // supervision key -> guest listener
	stopped  []string
	killed   []string
	rekeyed  [][2]string
	noListen bool
}

func newZDRig(t *testing.T) *zdRig {
	drainPeriod, minReadyWindow = 300*time.Millisecond, 2*time.Second
	t.Cleanup(func() { drainPeriod, minReadyWindow = 5*time.Second, 60*time.Second })
	m := testManager(t)
	r := &zdRig{m: m, port: freePort(t), vms: map[string]net.Listener{}}
	app := store.App{ID: store.NewID(), Name: "zd", Kind: store.KindMicroVM, Desired: "running",
		Runtime: store.RuntimeConfig{VCPUs: 1, MemoryMB: 128, ZeroDowntime: true},
		Net:     store.NetConfig{IP: "127.0.0.2", AltIP: "127.0.0.3", ProxyPort: r.port}}
	old := mkDep(t, m, app.ID, 2, store.DepRunning)
	app.ActiveDeployment = old.ID
	r.newDep = mkDep(t, m, app.ID, 1, store.DepStarting)
	m.Store.PutApp(app)
	r.app = app
	r.vms[app.ID] = fakeGuest(t, net.JoinHostPort("127.0.0.2", strconv.Itoa(r.port)), "old")

	m.createTap = func(string, store.NetworkSettings) error { return nil }
	m.pid = func(key string) int {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.vms[key] != nil {
			return 4242
		}
		return 0
	}
	m.startVM = func(s vmm.Spec) (int, error) {
		// The new guest's address is in its MAC (06:00:<ip bytes>).
		b := strings.Split(s.MAC, ":")
		ip := "127.0.0." + strconv.Itoa(mustHex(b[5]))
		go func() {
			time.Sleep(200 * time.Millisecond) // boot time
			if r.noListen {
				return
			}
			ln := fakeGuest(t, net.JoinHostPort(ip, strconv.Itoa(r.port)), "new")
			r.mu.Lock()
			if _, ok := r.vms[s.Key]; ok {
				r.vms[s.Key] = ln
			} else {
				ln.Close() // killed before it came up
			}
			r.mu.Unlock()
		}()
		r.mu.Lock()
		r.vms[s.Key] = nil
		r.mu.Unlock()
		return 5000, nil
	}
	m.stopKey = func(key string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if ln := r.vms[key]; ln != nil {
			ln.Close()
		}
		delete(r.vms, key)
		r.stopped = append(r.stopped, key)
		return nil
	}
	m.killKey = func(key string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if ln := r.vms[key]; ln != nil {
			ln.Close()
		}
		delete(r.vms, key)
		r.killed = append(r.killed, key)
	}
	m.rekey = func(from, to string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, busy := r.vms[to]; busy {
			return errors.New("busy")
		}
		r.vms[to] = r.vms[from]
		delete(r.vms, from)
		r.rekeyed = append(r.rekeyed, [2]string{from, to})
		return nil
	}
	// The old guest counts as running.
	return r
}

func mustHex(s string) int {
	n, _ := strconv.ParseInt(s, 16, 32)
	return int(n)
}

func TestZeroDowntimeSwap(t *testing.T) {
	r := newZDRig(t)
	if err := r.m.swapReady(r.app); err != nil {
		t.Fatalf("swapReady: %v", err)
	}
	// A client follows the app's address like the proxy does, all through the swap.
	var failures, served atomic.Int32
	answers := map[string]int{}
	var amu sync.Mutex
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			a, _ := r.m.Store.App(r.app.ID)
			c, err := net.DialTimeout("tcp", net.JoinHostPort(a.Net.IP, strconv.Itoa(r.port)), time.Second)
			if err != nil {
				failures.Add(1)
			} else {
				line, _ := bufio.NewReader(c).ReadString('\n')
				c.Close()
				amu.Lock()
				answers[strings.TrimSpace(line)]++
				amu.Unlock()
				served.Add(1)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var logb bytes.Buffer
	if err := r.m.swapRollout(r.app.ID, r.newDep.ID, &logb); err != nil {
		t.Fatalf("swap: %v\n%s", err, logb.String())
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	<-done

	if failures.Load() != 0 {
		t.Fatalf("%d of %d requests failed during the swap\n%s", failures.Load(), served.Load()+failures.Load(), logb.String())
	}
	amu.Lock()
	if answers["old"] == 0 || answers["new"] == 0 {
		t.Fatalf("answers %v", answers)
	}
	amu.Unlock()
	a, _ := r.m.Store.App(r.app.ID)
	if a.Net.IP != "127.0.0.3" || a.Net.AltIP != "127.0.0.2" || a.Net.Slot != 1 || a.ActiveDeployment != r.newDep.ID || a.PID != 5000 {
		t.Fatalf("app after swap: %+v", a.Net)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.stopped) != 1 || r.stopped[0] != r.app.ID || len(r.rekeyed) != 1 || r.rekeyed[0] != [2]string{nextKey(r.app.ID), r.app.ID} {
		t.Fatalf("stopped %v rekeyed %v", r.stopped, r.rekeyed)
	}
	if !strings.Contains(logb.String(), "switching traffic") {
		t.Fatalf("log:\n%s", logb.String())
	}
	// The next swap goes back to the first slot and address.
	if spec, _ := r.m.vmSpec(a); spec.Tap != slotTap(a.ID, 1) || !strings.HasSuffix(spec.Dir, "run-b") || spec.VMID != vmmID(a.ID)+"-b" {
		t.Fatalf("live spec: tap %s dir %s id %s", spec.Tap, spec.Dir, spec.VMID)
	}
}

func vmmID(id string) string { return vmm.VMID(id) }

func TestZeroDowntimeNotReadyKeepsOld(t *testing.T) {
	r := newZDRig(t)
	r.noListen = true
	var logb bytes.Buffer
	err := r.m.swapRollout(r.app.ID, r.newDep.ID, &logb)
	if err == nil || !strings.Contains(err.Error(), "old deployment keeps running") {
		t.Fatalf("err %v", err)
	}
	a, _ := r.m.Store.App(r.app.ID)
	if a.Net.IP != "127.0.0.2" || a.Net.Slot != 0 || a.ActiveDeployment == r.newDep.ID {
		t.Fatalf("app changed: %+v", a.Net)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.killed) != 1 || r.killed[0] != nextKey(r.app.ID) || len(r.stopped) != 0 || r.vms[r.app.ID] == nil {
		t.Fatalf("killed %v stopped %v", r.killed, r.stopped)
	}
}

func TestSwapReadyConditions(t *testing.T) {
	r := newZDRig(t)
	cases := map[string]func(a *store.App){
		"off":      func(a *store.App) { a.Runtime.ZeroDowntime = false },
		"no alt":   func(a *store.App) { a.Net.AltIP = "" },
		"volumes":  func(a *store.App) { a.Volumes = []store.Volume{{ID: "v"}} },
		"no port":  func(a *store.App) { a.Net.ProxyPort = 0 },
		"sleeping": func(a *store.App) { a.Sleeping = true },
	}
	for name, mod := range cases {
		a := r.app
		mod(&a)
		if err := r.m.swapReady(a); !errors.Is(err, errNoSwap) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
