package deploy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"firestarter/internal/proxy"
	"firestarter/internal/store"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// fakeVMs stands in for Firecracker: "booting" an app starts, after a delay,
// a TCP echo server on echoPort and an HTTP server on httpPort of 127.0.0.1.
type fakeVMs struct {
	mu        sync.Mutex
	up        map[string][]net.Listener
	boots     atomic.Int32
	stops     atomic.Int32
	bootDelay time.Duration
	bootErr   error
	noListen  bool
	echoPort  int
	httpPort  int
}

func (f *fakeVMs) install(m *Manager) {
	f.up = map[string][]net.Listener{}
	m.listenHost = "127.0.0.1"
	m.pid = func(id string) int {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.up[id] != nil {
			return 4242
		}
		return 0
	}
	m.stopFn = func(id string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, l := range f.up[id] {
			l.Close()
		}
		delete(f.up, id)
		f.stops.Add(1)
		return nil
	}
	m.sleepFn = func(id string) error { return m.stopFn(id) }
	m.resumeFn = func(id string) (string, error) { return "boot", m.bootFn(id) }
	m.bootFn = func(id string) error {
		f.boots.Add(1)
		if f.bootErr != nil {
			return f.bootErr
		}
		f.mu.Lock()
		f.up[id] = []net.Listener{} // the process exists; the guest is not listening yet
		f.mu.Unlock()
		if f.noListen {
			return nil
		}
		go func() {
			time.Sleep(f.bootDelay)
			echo, err1 := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.echoPort))
			web, err2 := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.httpPort))
			if err1 != nil || err2 != nil {
				panic(fmt.Sprint(err1, err2))
			}
			go func() {
				for {
					c, err := echo.Accept()
					if err != nil {
						return
					}
					go func() { io.Copy(c, c); c.Close() }()
				}
			}()
			go http.Serve(web, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello from the guest") }))
			f.mu.Lock()
			f.up[id] = []net.Listener{echo, web}
			f.mu.Unlock()
		}()
		return nil
	}
}

func sleepingApp(t *testing.T, m *Manager, f *fakeVMs) (store.App, int) {
	t.Helper()
	f.echoPort, f.httpPort = freePort(t), freePort(t)
	hostPort := freePort(t)
	a := store.App{
		ID: store.NewID(), Name: "lazy", Kind: store.KindUnikernel, Desired: "running", ActiveDeployment: "dep",
		Sleeping: true,
		Runtime:  store.RuntimeConfig{Scale: store.ScaleConfig{ToZero: true, IdleMin: 1, WakeTimeoutSec: 5}},
		Net: store.NetConfig{IP: "127.0.0.1", ProxyPort: f.httpPort, Domains: []string{"lazy.test"},
			Ports: []store.PortMap{{HostPort: hostPort, GuestPort: f.echoPort, Proto: "tcp"}}},
	}
	if err := m.Store.PutApp(a); err != nil {
		t.Fatal(err)
	}
	apps, _ := m.Store.Apps()
	m.syncListeners(apps)
	t.Cleanup(m.closeListeners)
	return a, hostPort
}

func echoOnce(addr, msg string) (string, error) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err := fmt.Fprintln(c, msg); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	return line, err
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestScaleToZeroTCP(t *testing.T) {
	m := testManager(t)
	f := &fakeVMs{bootDelay: 300 * time.Millisecond}
	f.install(m)
	a, hostPort := sleepingApp(t, m, f)
	addr := "127.0.0.1:" + strconv.Itoa(hostPort)

	// Concurrent first connections share a single boot and all get answered.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got, err := echoOnce(addr, fmt.Sprint("ping ", i))
			if err == nil && got != fmt.Sprintf("ping %d\n", i) {
				err = fmt.Errorf("echo returned %q", got)
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := f.boots.Load(); n != 1 {
		t.Fatalf("booted %d times, want 1", n)
	}
	cur, _ := m.Store.App(a.ID)
	st := m.Status(cur)
	if cur.Sleeping || st.State != "running" {
		t.Fatalf("after wake: sleeping=%v state=%s", cur.Sleeping, st.State)
	}
	if st.Scale == nil || st.Scale.WakeMS < 250 || st.Scale.Wakes != 1 {
		t.Fatalf("scale status %+v", st.Scale)
	}

	// An open connection keeps the app awake past the idle time.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connection to be counted", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.scale[a.ID].conns == 1 })
	m.scaleTick(time.Now().Add(2 * time.Minute))
	if f.stops.Load() != 0 {
		t.Fatal("slept with a connection open")
	}
	c.Close()
	waitFor(t, "connection to end", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.scale[a.ID].conns == 0 })

	// Not idle long enough yet.
	m.scaleTick(time.Now().Add(30 * time.Second))
	if f.stops.Load() != 0 {
		t.Fatal("slept before the idle time")
	}
	m.scaleTick(time.Now().Add(61 * time.Second))
	if f.stops.Load() != 1 {
		t.Fatal("did not sleep after the idle time")
	}
	cur, _ = m.Store.App(a.ID)
	if st := m.Status(cur); !cur.Sleeping || st.State != "sleeping" {
		t.Fatalf("after idle: sleeping=%v state=%s", cur.Sleeping, st.State)
	}

	// And it wakes again.
	if got, err := echoOnce(addr, "again"); err != nil || got != "again\n" {
		t.Fatalf("second wake: %q %v", got, err)
	}
	if f.boots.Load() != 2 {
		t.Fatalf("booted %d times, want 2", f.boots.Load())
	}
}

func TestScaleToZeroHTTPProxy(t *testing.T) {
	m := testManager(t)
	f := &fakeVMs{bootDelay: 200 * time.Millisecond}
	f.install(m)
	a, _ := sleepingApp(t, m, f)
	px := proxy.New(t.TempDir(), m.Routes)
	px.Waker = m

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://lazy.test/", nil)
	px.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "hello from the guest" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if f.boots.Load() != 1 {
		t.Fatalf("booted %d times", f.boots.Load())
	}
	// Requests to an awake app do not boot again.
	rec = httptest.NewRecorder()
	px.ServeHTTP(rec, httptest.NewRequest("GET", "http://lazy.test/", nil))
	if rec.Code != 200 || f.boots.Load() != 1 {
		t.Fatalf("second request: %d, boots %d", rec.Code, f.boots.Load())
	}
	// A deliberately stopped app is not woken.
	m.Store.UpdateApp(a.ID, func(x *store.App) { x.Desired, x.Sleeping = "stopped", false })
	m.stopFn(a.ID)
	if err := m.Wake(context.Background(), a.ID, f.httpPort); err != nil {
		t.Fatal(err)
	}
	if f.boots.Load() != 1 {
		t.Fatal("woke a stopped app")
	}
}

func TestScaleToZeroFailures(t *testing.T) {
	m := testManager(t)
	f := &fakeVMs{bootErr: errors.New("no kvm")}
	f.install(m)
	a, _ := sleepingApp(t, m, f)

	err := m.Wake(context.Background(), a.ID, f.httpPort)
	if err == nil {
		t.Fatal("wake with a failing boot succeeded")
	}
	cur, _ := m.Store.App(a.ID)
	st := m.Status(cur)
	if !cur.Sleeping || st.Scale.LastWakeError == "" {
		t.Fatalf("after failed wake: sleeping=%v err=%q", cur.Sleeping, st.Scale.LastWakeError)
	}

	// The guest boots but never listens: the request gives up after the timeout.
	f.bootErr, f.noListen = nil, true
	m.Store.UpdateApp(a.ID, func(x *store.App) { x.Runtime.Scale.WakeTimeoutSec = 1 })
	start := time.Now()
	err = m.Wake(context.Background(), a.ID, f.httpPort)
	if !errors.Is(err, ErrWakeTimeout) {
		t.Fatalf("got %v, want timeout", err)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 3*time.Second {
		t.Fatalf("timeout took %s", d)
	}

	// Turning scale to zero off while asleep starts the app normally.
	m.Store.UpdateApp(a.ID, func(x *store.App) { x.Sleeping, x.Runtime.Scale.ToZero = true, false })
	m.stopFn(a.ID)
	m.scaleTick(time.Now())
	cur, _ = m.Store.App(a.ID)
	if cur.Sleeping {
		t.Fatal("still sleeping after scale to zero was disabled")
	}
}
