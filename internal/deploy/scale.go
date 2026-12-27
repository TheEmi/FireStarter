package deploy

// Scale to zero.
//
// An app with Runtime.Scale.ToZero is shut down after Scale.IdleMin minutes
// without traffic and marked Sleeping. Its memory and CPU are returned to the
// host; the tap device is removed. Traffic reaches a sleeping app only through
// FireStarter itself:
//
//   - the reverse proxy (domains) calls Hold + Wake before forwarding;
//   - TCP port forwards of such apps are not DNATed by nftables but served by
//     a listener in FireStarter (see listeners below), which does the same.
//
// Wake boots the VM (once, however many requests arrive together) and waits
// until the guest port accepts connections, so the first request is answered
// rather than refused. Activity is counted from those two paths only:
// requests in flight and open connections keep an app awake, and the idle
// timer starts when the last one ends.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"time"

	"firestarter/internal/store"
)

// scaleState is the in-memory activity record of one app.
type scaleState struct {
	conns    int           // requests / connections in flight through FireStarter
	last     time.Time     // last time a request started or ended, or the VM booted
	wokeAt   time.Time     // when the last wake started
	ready    bool          // the guest port answered after the last wake
	wakeTime time.Duration // from the start of the last wake until the guest port answered
	wakeKind string        // resume / boot
	snapNote string        // why the last sleep or wake did not use a snapshot
	wakes    int
	sleeps   int
	sleptAt  time.Time
	wakeErr  string
}

// transition is an in-progress sleep or wake of one app.
type transition struct {
	wake bool
	done chan struct{}
	err  error
}

// ScaleStatus is reported with the app status.
type ScaleStatus struct {
	Sleeping      bool          `json:"sleeping"`
	Waking        bool          `json:"waking"`
	Connections   int           `json:"connections"`
	LastActivity  time.Time     `json:"last_activity,omitzero"`
	SleepsAt      time.Time     `json:"sleeps_at,omitzero"` // when the VM goes to sleep if no traffic arrives
	SleptAt       time.Time     `json:"slept_at,omitzero"`
	Mode          string        `json:"mode"`                // suspend / stop
	WakeMS        int64         `json:"wake_ms,omitempty"`   // last wake: until the guest port answered
	WakeKind      string        `json:"wake_kind,omitempty"` // last wake: resume / boot
	Snapshot      *SnapshotInfo `json:"snapshot,omitempty"`
	SnapshotNote  string        `json:"snapshot_note,omitempty"`
	Wakes         int           `json:"wakes"`
	Sleeps        int           `json:"sleeps"`
	LastWakeError string        `json:"last_wake_error,omitempty"`
	ListenErrors  []string      `json:"listen_errors,omitempty"`
}

func (m *Manager) running(appID string) bool { return m.pid(appID) > 0 }

func (m *Manager) scaleLocked(appID string) *scaleState {
	s, ok := m.scale[appID]
	if !ok {
		s = &scaleState{}
		m.scale[appID] = s
	}
	return s
}

// touch records activity, e.g. a boot.
func (m *Manager) touch(appID string) {
	m.mu.Lock()
	m.scaleLocked(appID).last = time.Now()
	m.mu.Unlock()
}

// Hold marks a request or connection to the app as in flight. The returned
// function ends it; until then the app does not go to sleep.
func (m *Manager) Hold(appID string) func() {
	m.mu.Lock()
	s := m.scaleLocked(appID)
	s.conns++
	s.last = time.Now()
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			s := m.scaleLocked(appID)
			s.conns--
			s.last = time.Now()
			m.mu.Unlock()
		})
	}
}

// ErrWakeTimeout is returned when the guest did not accept connections in time.
var ErrWakeTimeout = errors.New("the application did not start in time")

// Wake makes sure the app can take a connection on the given guest port.
// For an app that is awake this returns at once. For a sleeping app it boots
// the VM (shared by all concurrent callers) and waits for the port to accept,
// at most Scale.WakeTimeoutSec. Apps that are stopped on purpose stay stopped.
func (m *Manager) Wake(ctx context.Context, appID string, port int) error {
	timeoutSet := false
	for {
		m.mu.Lock()
		app, err := m.Store.App(appID)
		if err != nil {
			m.mu.Unlock()
			return err
		}
		if !timeoutSet {
			timeoutSet = true
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, app.Runtime.Scale.WakeTimeout())
			defer cancel()
		}
		if t := m.trans[appID]; t != nil {
			m.mu.Unlock()
			select {
			case <-t.done:
			case <-ctx.Done():
				return ErrWakeTimeout
			}
			if t.wake && t.err != nil {
				return t.err
			}
			continue
		}
		if !app.Sleeping {
			s := m.scaleLocked(appID)
			fresh := !s.wokeAt.IsZero() && time.Since(s.wokeAt) < app.Runtime.Scale.WakeTimeout()
			m.mu.Unlock()
			if fresh && port > 0 && app.Desired == "running" && m.running(appID) {
				// Booted moments ago: the guest may not listen yet.
				return m.waitReady(ctx, app, port)
			}
			return nil
		}
		t := &transition{wake: true, done: make(chan struct{})}
		m.trans[appID] = t
		m.mu.Unlock()
		go func() {
			t.err = m.wakeNow(appID)
			m.mu.Lock()
			delete(m.trans, appID)
			m.mu.Unlock()
			close(t.done)
		}()
	}
}

// wakeNow boots a sleeping app.
func (m *Manager) wakeNow(appID string) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	app, err := m.Store.App(appID)
	if err != nil {
		return err
	}
	if !app.Sleeping {
		return nil
	}
	m.mu.Lock()
	s := m.scaleLocked(appID)
	s.wokeAt, s.ready, s.wakeErr = time.Now(), false, ""
	delete(m.crashes, appID)
	m.mu.Unlock()
	kind := "running"
	if !m.running(appID) {
		if kind, err = m.resumeFn(appID); err != nil {
			m.mu.Lock()
			s.wakeErr = fmt.Sprintf("%v (%s)", err, time.Now().Format(time.RFC3339))
			m.mu.Unlock()
			log.Printf("wake %s: %v", app.Name, err)
			return fmt.Errorf("waking the application failed: %w", err)
		}
	}
	m.mu.Lock()
	s.wakes++
	s.wakeKind = kind
	m.mu.Unlock()
	_, err = m.Store.UpdateApp(appID, func(a *store.App) { a.Sleeping = false })
	log.Printf("%s woke up", app.Name)
	return err
}

// waitReady polls the guest port until it accepts a connection.
func (m *Manager) waitReady(ctx context.Context, app store.App, port int) error {
	addr := net.JoinHostPort(app.Net.IP, strconv.Itoa(port))
	delay := 20 * time.Millisecond
	var d net.Dialer
	for {
		dctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		c, err := d.DialContext(dctx, "tcp", addr)
		cancel()
		if err == nil {
			c.Close()
			m.mu.Lock()
			s := m.scaleLocked(app.ID)
			if !s.ready && !s.wokeAt.IsZero() {
				s.ready = true
				s.wakeTime = time.Since(s.wokeAt)
			}
			m.mu.Unlock()
			return nil
		}
		if !m.running(app.ID) {
			return errors.New("the VM exited while starting; see its console log")
		}
		select {
		case <-ctx.Done():
			return ErrWakeTimeout
		case <-time.After(delay):
		}
		delay = min(delay*2, 250*time.Millisecond)
	}
}

// ErrBusy is returned by Sleep when requests are in flight.
var ErrBusy = errors.New("the application has requests in flight")

// Sleep scales the app to zero. Unless force is set it refuses while
// requests or connections are in flight.
func (m *Manager) Sleep(appID string, force bool) error {
	app, err := m.Store.App(appID)
	if err != nil {
		return err
	}
	if !app.Runtime.Scale.ToZero {
		return errors.New("scale to zero is not enabled for this application")
	}
	m.mu.Lock()
	if m.trans[appID] != nil {
		m.mu.Unlock()
		return errors.New("the application is already starting or stopping")
	}
	if !force && m.scaleLocked(appID).conns > 0 {
		m.mu.Unlock()
		return ErrBusy
	}
	t := &transition{done: make(chan struct{})}
	m.trans[appID] = t
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.trans, appID)
		m.mu.Unlock()
		close(t.done)
	}()

	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	app, err = m.Store.App(appID)
	if err != nil {
		return err
	}
	if app.Desired != "running" || app.ActiveDeployment == "" {
		return errors.New("the application is not running")
	}
	if app.Sleeping {
		return nil
	}
	// Mark first so the exit is not treated as a crash.
	if _, err := m.Store.UpdateApp(appID, func(a *store.App) { a.Sleeping = true }); err != nil {
		return err
	}
	t.err = m.sleepFn(appID)
	m.mu.Lock()
	s := m.scaleLocked(appID)
	s.sleeps++
	s.sleptAt = time.Now()
	m.mu.Unlock()
	if t.err == nil {
		log.Printf("%s scaled to zero after %s idle", app.Name, app.Runtime.Scale.Idle())
	}
	return t.err
}

// scaleLoop puts idle apps to sleep.
func (m *Manager) scaleLoop() {
	for {
		time.Sleep(10 * time.Second)
		m.scaleTick(time.Now())
	}
}

func (m *Manager) scaleTick(now time.Time) {
	apps, err := m.Store.Apps()
	if err != nil {
		return
	}
	for _, a := range apps {
		if a.Sleeping && (!a.Runtime.Scale.ToZero || a.Desired != "running") {
			// Scale to zero was turned off (or the app stopped) while asleep.
			m.Store.UpdateApp(a.ID, func(x *store.App) { x.Sleeping = false })
			if a.Desired == "running" {
				go func(id, name string) {
					if err := m.Start(id); err != nil {
						log.Printf("start %s: %v", name, err)
					}
				}(a.ID, a.Name)
			}
			continue
		}
		if !a.Runtime.Scale.ToZero || a.Desired != "running" || a.Sleeping || !m.running(a.ID) || m.Building(a.ID) {
			continue
		}
		m.mu.Lock()
		s := m.scaleLocked(a.ID)
		if s.last.IsZero() {
			s.last = now // e.g. after a FireStarter restart: start counting now
		}
		idle := s.conns == 0 && now.Sub(s.last) >= a.Runtime.Scale.Idle() && m.trans[a.ID] == nil
		m.mu.Unlock()
		if idle {
			if err := m.Sleep(a.ID, false); err != nil && !errors.Is(err, ErrBusy) {
				log.Printf("sleep %s: %v", a.Name, err)
			}
		}
	}
}

func (m *Manager) scaleStatus(app store.App) *ScaleStatus {
	if !app.Runtime.Scale.ToZero && !app.Sleeping {
		return nil
	}
	snap := m.snapshotInfo(app.ID)
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.scaleLocked(app.ID)
	st := &ScaleStatus{
		Snapshot: snap,
		Sleeping: app.Sleeping, Connections: s.conns, LastActivity: s.last, SleptAt: s.sleptAt,
		Wakes: s.wakes, Sleeps: s.sleeps, LastWakeError: s.wakeErr, Mode: "suspend",
		WakeKind: s.wakeKind, SnapshotNote: s.snapNote,
	}
	if !app.Runtime.Scale.Suspend() {
		st.Mode = "stop"
	}
	if t := m.trans[app.ID]; t != nil && t.wake {
		st.Waking = true
	}
	if s.wakeTime > 0 {
		st.WakeMS = s.wakeTime.Milliseconds()
	}
	if !app.Sleeping && s.conns == 0 && !s.last.IsZero() {
		st.SleepsAt = s.last.Add(app.Runtime.Scale.Idle())
	}
	for key, e := range m.lnErr {
		if listenerApp(key) == app.ID {
			st.ListenErrors = append(st.ListenErrors, e)
		}
	}
	sortStrings(st.ListenErrors)
	return st
}

// ---------------- TCP port forwards of scale-to-zero apps ----------------

type portListener struct {
	appID     string
	hostPort  int
	guestPort int
	ln        net.Listener
}

func listenerKey(appID string, hostPort int) string { return appID + "/" + strconv.Itoa(hostPort) }

func listenerApp(key string) string {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] == '/' {
			return key[:i]
		}
	}
	return key
}

// ScaledPort reports whether a TCP port forward is served by FireStarter's own
// listener instead of nftables DNAT.
func ScaledPort(a store.App, pm store.PortMap) bool {
	return a.Runtime.Scale.ToZero && pm.Proto != "udp"
}

// syncListeners opens and closes host listeners to match the apps.
func (m *Manager) syncListeners(apps []store.App) {
	want := map[string]portListener{}
	for _, a := range apps {
		if a.Net.IP == "" {
			continue
		}
		for _, pm := range a.Net.Ports {
			if ScaledPort(a, pm) && pm.HostPort > 0 && pm.GuestPort > 0 {
				want[listenerKey(a.ID, pm.HostPort)] = portListener{appID: a.ID, hostPort: pm.HostPort, guestPort: pm.GuestPort}
			}
		}
	}
	m.lnMu.Lock()
	defer m.lnMu.Unlock()
	for key, l := range m.listeners {
		if w, ok := want[key]; !ok || w.guestPort != l.guestPort {
			l.ln.Close()
			delete(m.listeners, key)
		}
	}
	m.mu.Lock()
	for key := range m.lnErr {
		if _, ok := want[key]; !ok {
			delete(m.lnErr, key)
		}
	}
	m.mu.Unlock()
	for key, w := range want {
		if _, ok := m.listeners[key]; ok {
			continue
		}
		ln, err := net.Listen("tcp", m.listenHost+":"+strconv.Itoa(w.hostPort))
		m.mu.Lock()
		if err != nil {
			m.lnErr[key] = fmt.Sprintf("port %d: %v", w.hostPort, err)
		} else {
			delete(m.lnErr, key)
		}
		m.mu.Unlock()
		if err != nil {
			log.Printf("scale-to-zero listener: %v", err)
			continue
		}
		l := &portListener{appID: w.appID, hostPort: w.hostPort, guestPort: w.guestPort, ln: ln}
		m.listeners[key] = l
		go m.acceptLoop(l)
	}
}

func (m *Manager) acceptLoop(l *portListener) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go m.serveConn(l, c)
	}
}

func (m *Manager) serveConn(l *portListener, c net.Conn) {
	defer c.Close()
	release := m.Hold(l.appID)
	defer release()
	if err := m.Wake(context.Background(), l.appID, l.guestPort); err != nil {
		log.Printf("port %d: %v", l.hostPort, err)
		return
	}
	app, err := m.Store.App(l.appID)
	if err != nil || !m.running(l.appID) {
		return // stopped on purpose: refuse rather than hang
	}
	up, err := net.DialTimeout("tcp", net.JoinHostPort(app.Net.IP, strconv.Itoa(l.guestPort)), 5*time.Second)
	if err != nil {
		log.Printf("port %d: %v", l.hostPort, err)
		return
	}
	defer up.Close()
	pipe(c, up)
}

// pipe copies both ways and propagates half-closes.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// closeListeners is used by tests.
func (m *Manager) closeListeners() { m.syncListeners(nil) }
