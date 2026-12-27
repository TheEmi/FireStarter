package deploy

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

// Zero-downtime deploys. A normal rollout stops the running VM and then boots
// the new deployment, so the app is down for the boot time. A zero-downtime
// app owns two addresses (Net.IP and Net.AltIP) and two slots (tap device and
// run directory). The new deployment boots in the free slot on the second
// address while the old VM keeps serving; once it accepts connections (and
// passes the health check, if one is set), the app's addresses swap, so the
// proxy, port forwards and firewall rules point at the new VM, and the old VM
// is stopped after a short drain period. If the new VM never becomes ready it
// is discarded and the old one keeps running.
//
// The app's address changes with every such deploy, which is invisible
// through domains and port forwards; other VMs that talk to it by IP see it
// alternate between the two addresses.

// Variables so tests can shorten them.
var (
	drainPeriod    = 5 * time.Second
	minReadyWindow = 60 * time.Second
)

var errNoSwap = errors.New("zero-downtime not possible")

// swapReady reports whether a rollout of app can overlap the old and new VM.
func (m *Manager) swapReady(app store.App) error {
	switch {
	case !app.Runtime.ZeroDowntime:
		return errNoSwap
	case app.Net.AltIP == "":
		return fmt.Errorf("%w: no second address (save the app settings again)", errNoSwap)
	case len(app.Volumes) > 0:
		return fmt.Errorf("%w: the app has volumes", errNoSwap)
	case primaryPort(app) == 0:
		return fmt.Errorf("%w: no guest port to check readiness on", errNoSwap)
	case app.Sleeping || m.pid(app.ID) == 0:
		return fmt.Errorf("%w: the app is not running", errNoSwap)
	}
	return nil
}

func nextKey(appID string) string { return appID + "~next" }

// swapRollout boots depID next to the running VM and moves traffic over.
func (m *Manager) swapRollout(appID, depID string, logw io.Writer) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	app, err := m.Store.App(appID)
	if err != nil {
		return err
	}
	if err := m.swapReady(app); err != nil {
		return err
	}
	d, err := m.Store.Deployment(depID)
	if err != nil {
		return err
	}
	next := app
	next.Net.IP, next.Net.AltIP = app.Net.AltIP, app.Net.IP
	next.Net.Slot = 1 - app.Net.Slot
	next.ActiveDeployment = depID
	spec, err := m.specFor(next, d)
	if err != nil {
		return err
	}
	spec.Key = nextKey(appID)
	os.MkdirAll(spec.Dir, 0o755)
	os.Truncate(vmm.ConsoleLog(spec.Dir), 0) // each slot's console starts fresh

	settings := m.Store.Settings()
	if err := m.createTap(spec.Tap, settings.Network); err != nil {
		return fmt.Errorf("create tap: %w", err)
	}
	discard := func() {
		m.killKey(spec.Key)
		m.Net.DeleteTap(spec.Tap)
	}
	fmt.Fprintf(logw, "zero-downtime: booting the new VM on %s while %s keeps serving\n", next.Net.IP, app.Net.IP)
	pid, err := m.startVM(spec)
	if err != nil {
		m.Net.DeleteTap(spec.Tap)
		return err
	}
	window := minReadyWindow
	if app.Runtime.Scale.WakeTimeoutSec > 0 { // a slow-starting app may have asked for longer
		window = max(window, app.Runtime.Scale.WakeTimeout())
	}
	if err := waitServing(next, window); err != nil {
		discard()
		return fmt.Errorf("the new VM did not become ready within %s (%v); the old deployment keeps running", window, err)
	}
	fmt.Fprintf(logw, "zero-downtime: new VM is ready, switching traffic to %s\n", next.Net.IP)

	oldSlot, oldPID := app.Net.Slot, m.pid(appID)
	if _, err := m.Store.UpdateApp(appID, func(a *store.App) {
		a.Net.IP, a.Net.AltIP, a.Net.Slot, a.Net.MAC = next.Net.IP, next.Net.AltIP, next.Net.Slot, spec.MAC
		a.ActiveDeployment, a.Desired, a.Sleeping = depID, "running", false
	}); err != nil {
		discard()
		return err
	}
	if err := m.ApplyRules(); err != nil {
		fmt.Fprintf(logw, "warning: applying firewall rules: %v\n", err)
	}

	fmt.Fprintf(logw, "zero-downtime: draining the old VM (pid %d) for %s\n", oldPID, drainPeriod)
	time.Sleep(drainPeriod)
	if err := m.stopKey(appID); err != nil {
		log.Printf("%s: stopping the old VM: %v", app.Name, err)
	}
	m.Net.DeleteTap(slotTap(appID, oldSlot))
	if err := m.rekey(spec.Key, appID); err != nil {
		return fmt.Errorf("take over the new VM: %w", err)
	}
	m.Store.UpdateApp(appID, func(a *store.App) { a.PID = pid })
	m.mu.Lock()
	delete(m.health, appID)
	delete(m.crashes, appID)
	m.mu.Unlock()
	m.discardSnapshot(appID)
	m.saveBootHash(appID, m.specHash(spec))
	m.touch(appID)
	fmt.Fprintf(logw, "zero-downtime: old VM stopped\n")
	return nil
}

// waitServing waits for the app's primary port on its (new) address, then
// for its health check, if it has one.
func waitServing(app store.App, window time.Duration) error {
	deadline := time.Now().Add(window)
	if err := probe(app.Net.IP, primaryPort(app), window); err != nil {
		return err
	}
	if app.Runtime.HealthPath == "" || app.Net.ProxyPort == 0 {
		return nil
	}
	url := fmt.Sprintf("http://%s:%d/%s", app.Net.IP, app.Net.ProxyPort, strings.TrimPrefix(app.Runtime.HealthPath, "/"))
	client := &http.Client{Timeout: 3 * time.Second}
	last := ""
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if resp.StatusCode < 400 {
				return nil
			}
			last = resp.Status
		} else {
			last = err.Error()
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("health check %s: %s", app.Runtime.HealthPath, last)
}
