// Package deploy orchestrates the life cycle of apps: building deployments,
// booting/stopping VMs, restart policies, health checks and networking state.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"firestarter/internal/build"
	"firestarter/internal/gitsrc"
	"firestarter/internal/monitor"
	"firestarter/internal/netmgr"
	"firestarter/internal/notify"
	"firestarter/internal/proxy"
	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

type Manager struct {
	Store   *store.Store
	DataDir string
	Net     *netmgr.Manager
	VMM     *vmm.Manager
	Notify  *notify.Notifier // optional
	// DHCP gives unikernels whose kernel ignores netdev.ip their address
	// (optional; see netmgr.DHCPServer).
	DHCP *netmgr.DHCPServer

	buildSem chan struct{}
	gate     sync.RWMutex // builds hold it shared; cache pruning takes it exclusively
	jan      janitorState

	mu            sync.Mutex
	appLocks      map[string]*sync.Mutex
	cancels       map[string]context.CancelFunc // deployment id -> cancel
	health        map[string]Health
	crashes       map[string][]time.Time
	lastExit      map[string]string
	diskWarned    time.Time
	healthFails   map[string]int  // consecutive failed health checks
	healthAlerted map[string]bool // an unhealthy notification was sent

	// scale to zero (scale.go); guarded by mu, listeners by lnMu
	scale      map[string]*scaleState
	trans      map[string]*transition
	lnErr      map[string]string
	lnMu       sync.Mutex
	listeners  map[string]*portListener
	listenHost string // bind address of scale-to-zero port listeners ("" = all)
	// VM hooks, replaced in tests. The *Fn hooks are called with the app lock held.
	bootFn     func(appID string) error           // cold boot
	stopFn     func(appID string) error           // shut down
	sleepFn    func(appID string) error           // suspend to a snapshot, or shut down
	resumeFn   func(appID string) (string, error) // resume from a snapshot, or boot; reports "resume" / "boot"
	snapshotVM func(appID, state, mem string) error
	restoreVM  func(s vmm.Spec, state, mem string) (int, error)
	createTap  func(name string, ns store.NetworkSettings) error
	versionFn  func() string
	pid        func(appID string) int
	// zero-downtime hooks (VMs addressed by supervision key)
	startVM func(s vmm.Spec) (int, error)
	stopKey func(key string) error
	killKey func(key string)
	rekey   func(from, to string) error
}

type Health struct {
	OK      bool      `json:"ok"`
	Checked time.Time `json:"checked"`
	Error   string    `json:"error,omitempty"`
}

func New(st *store.Store, dataDir string, nm *netmgr.Manager) *Manager {
	s := st.Settings()
	m := &Manager{
		Store: st, DataDir: dataDir, Net: nm,
		buildSem: make(chan struct{}, max(1, s.Build.MaxConcurrent)),
		appLocks: map[string]*sync.Mutex{}, cancels: map[string]context.CancelFunc{},
		health: map[string]Health{}, crashes: map[string][]time.Time{}, lastExit: map[string]string{},
		scale: map[string]*scaleState{}, trans: map[string]*transition{}, lnErr: map[string]string{},
		listeners: map[string]*portListener{},
	}
	m.VMM = vmm.New(s.Build.FirecrackerBin, m.onExit)
	m.bootFn, m.stopFn, m.sleepFn, m.resumeFn = m.bootLocked, m.stopLocked, m.suspendLocked, m.resumeLocked
	m.snapshotVM, m.restoreVM, m.createTap = m.VMM.Snapshot, m.VMM.Restore, nm.CreateTap
	m.pid = m.VMM.PID
	m.startVM, m.killKey, m.rekey = m.VMM.Start, m.VMM.Kill, m.VMM.Rekey
	m.stopKey = func(key string) error { return m.VMM.Stop(key, m.stopTimeout(key)) }
	return m
}

func (m *Manager) appLock(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.appLocks[id]
	if !ok {
		l = &sync.Mutex{}
		m.appLocks[id] = l
	}
	return l
}

// DefaultKernel is <data>/kernels/vmlinux (installed by deploy/install.sh),
// resolved so that a deployment keeps the kernel file it was built with.
func (m *Manager) DefaultKernel() string {
	p, err := filepath.EvalSymlinks(filepath.Join(m.DataDir, "kernels", "vmlinux"))
	if err != nil {
		return ""
	}
	return p
}

func (m *Manager) AppDir(id string) string { return filepath.Join(m.DataDir, "apps", id) }

// RunDir is the runtime directory (API socket, console log, env drive) of the
// app's live VM. Zero-downtime apps alternate between two slots, so a new
// deployment can boot while the old one still runs.
func (m *Manager) RunDir(id string) string {
	slot := 0
	if a, err := m.Store.App(id); err == nil {
		slot = a.Net.Slot
	}
	return m.slotDir(id, slot)
}

func (m *Manager) slotDir(id string, slot int) string {
	if slot == 1 {
		return filepath.Join(m.AppDir(id), "run-b")
	}
	return filepath.Join(m.AppDir(id), "run")
}

// slotTap is the tap device of a slot.
func slotTap(id string, slot int) string {
	if slot == 1 {
		return netmgr.TapName(id) + "b"
	}
	return netmgr.TapName(id)
}

func (m *Manager) liveTap(id string) string {
	slot := 0
	if a, err := m.Store.App(id); err == nil {
		slot = a.Net.Slot
	}
	return slotTap(id, slot)
}
func (m *Manager) DepDir(app, dep string) string {
	return filepath.Join(m.AppDir(app), "deployments", dep)
}
func (m *Manager) BuildLog(app, dep string) string {
	return filepath.Join(m.DepDir(app, dep), "build.log")
}
func (m *Manager) ConsoleLog(app string) string { return vmm.ConsoleLog(m.RunDir(app)) }

// Init brings host networking up and reconciles VMs after a (re)start.
func (m *Manager) Init() error {
	// Steps that do not need host networking come first, so a broken bridge
	// or missing root does not orphan running VMs or stop the background loops.
	deps, _ := m.Store.Deployments("", 200)
	for _, d := range deps {
		// Deployments that were mid-flight when we stopped can never finish.
		if d.Status == store.DepQueued || d.Status == store.DepBuilding || d.Status == store.DepStarting {
			m.Store.UpdateDeployment(d.ID, func(d *store.Deployment) {
				d.Status, d.Error = store.DepFailed, "interrupted by firestarter restart"
				now := time.Now()
				d.FinishedAt = &now
			})
		}
	}
	apps, err := m.Store.Apps()
	if err != nil {
		return err
	}
	toStart := []store.App{}
	for _, a := range apps {
		if m.VMM.Reattach(a.ID, a.PID, m.RunDir(a.ID)) {
			log.Printf("reattached to %s (pid %d)", a.Name, a.PID)
			if a.Sleeping {
				m.Store.UpdateApp(a.ID, func(x *store.App) { x.Sleeping = false })
			}
			continue
		}
		if a.Sleeping && a.Runtime.Scale.ToZero && a.Desired == "running" {
			log.Printf("%s is scaled to zero; it starts on the next request", a.Name)
			continue
		}
		if a.Desired == "running" && a.ActiveDeployment != "" {
			toStart = append(toStart, a)
		}
	}
	m.syncListeners(apps) // scale-to-zero ports do not depend on the bridge
	go m.healthLoop()
	go m.janitorLoop()
	go m.scaleLoop()

	s := m.Store.Settings()
	if err := m.Net.EnsureBridge(s.Network); err != nil {
		return fmt.Errorf("network setup: %w", err)
	}
	if err := m.ApplyRules(); err != nil {
		return err
	}
	for _, a := range toStart {
		if err := m.Start(a.ID); err != nil {
			log.Printf("start %s: %v", a.Name, err)
		}
	}
	return nil
}

// ApplyRules regenerates the nftables ruleset from all apps and opens the
// listeners of scale-to-zero port forwards (which are not DNATed).
func (m *Manager) ApplyRules() error {
	apps, err := m.Store.Apps()
	if err != nil {
		return err
	}
	m.syncListeners(apps)
	st := m.Store.Settings()
	if m.DHCP != nil {
		m.DHCP.Ensure(st.Network.Bridge) // logs its own failure; VMs with netdev.ip do not need it
	}
	return m.Net.ApplyRules(netmgr.WithProxyPorts(st.Network, st.Proxy), apps)
}

// DHCPLease answers the DHCP server: the address FireStarter assigned to the
// VM with this MAC (either slot of a zero-downtime app).
func (m *Manager) DHCPLease(mac net.HardwareAddr) (netmgr.DHCPLease, bool) {
	apps, err := m.Store.Apps()
	if err != nil {
		return netmgr.DHCPLease{}, false
	}
	for _, a := range apps {
		for _, ip := range []string{a.Net.IP, a.Net.AltIP} {
			if ip == "" || !strings.EqualFold(netmgr.MACFor(ip), mac.String()) {
				continue
			}
			addr, err := netip.ParseAddr(ip)
			if err != nil {
				return netmgr.DHCPLease{}, false
			}
			return netmgr.DHCPLease{IP: addr, Hostname: hostname(a.Name)}, true
		}
	}
	return netmgr.DHCPLease{}, false
}

// ---------------- deployments ----------------

// Deploy queues a build + rollout of the app.
func (m *Manager) Deploy(appID, trigger, commit, message string) (store.Deployment, error) {
	app, err := m.Store.App(appID)
	if err != nil {
		return store.Deployment{}, err
	}
	d := store.Deployment{
		ID: store.NewID(), AppID: app.ID, Commit: commit, Message: message,
		Trigger: trigger, Status: store.DepQueued, CreatedAt: time.Now(),
	}
	if err := m.Store.PutDeployment(d); err != nil {
		return d, err
	}
	os.MkdirAll(m.DepDir(app.ID, d.ID), 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.cancels[d.ID] = cancel
	m.mu.Unlock()
	go m.run(ctx, d)
	return d, nil
}

func (m *Manager) Cancel(depID string) bool {
	m.mu.Lock()
	cancel, ok := m.cancels[depID]
	m.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func (m *Manager) finish(d store.Deployment, status store.DeployStatus, errMsg string) {
	m.Store.UpdateDeployment(d.ID, func(x *store.Deployment) {
		now := time.Now()
		x.Status, x.Error, x.FinishedAt = status, errMsg, &now
	})
	m.mu.Lock()
	delete(m.cancels, d.ID)
	m.mu.Unlock()
}

func (m *Manager) setStatus(id string, st store.DeployStatus) {
	m.Store.UpdateDeployment(id, func(x *store.Deployment) { x.Status = st })
}

func (m *Manager) run(ctx context.Context, d store.Deployment) {
	logf, err := os.OpenFile(m.BuildLog(d.AppID, d.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		m.finish(d, store.DepFailed, err.Error())
		return
	}
	defer logf.Close()
	logw := &tsWriter{w: logf}
	fail := func(err error) {
		status := store.DepFailed
		if errors.Is(err, context.Canceled) {
			status = store.DepCancelled
		}
		fmt.Fprintf(logw, "\n✗ deployment %s: %v\n", status, err)
		m.finish(d, status, err.Error())
		m.retain(d.AppID) // failed builds must not leave artifacts behind
		if status == store.DepFailed {
			if app, aerr := m.Store.App(d.AppID); aerr == nil {
				cur, _ := m.Store.Deployment(d.ID)
				m.deployEvent(app, cur, false, 0, err.Error())
			}
		}
	}
	began := time.Now()

	// One build per app at a time, and a global concurrency limit.
	lock := m.appLock("build:" + d.AppID)
	fmt.Fprintf(logw, "deployment %s queued (trigger: %s)\n", d.ID, d.Trigger)
	lock.Lock()
	defer lock.Unlock()
	select {
	case m.buildSem <- struct{}{}:
	case <-ctx.Done():
		fail(ctx.Err())
		return
	}
	released := false
	release := func() {
		if !released {
			released = true
			<-m.buildSem
		}
	}
	defer release()

	settings := m.Store.Settings()
	app, err := m.Store.App(d.AppID)
	if err != nil {
		fail(err)
		return
	}
	timeout := time.Duration(max(1, settings.Build.BuildTimeoutMin)) * time.Minute
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	m.setStatus(d.ID, store.DepBuilding)
	if err := m.ensureSpace(logw); err != nil {
		fail(err)
		return
	}
	m.gate.RLock()
	gateHeld := true
	releaseGate := func() {
		if gateHeld {
			gateHeld = false
			m.gate.RUnlock()
		}
	}
	defer releaseGate()
	workDir := filepath.Join(m.DataDir, "builds", d.ID)
	defer os.RemoveAll(workDir)
	if app.Image == "" {
		var src *store.Source
		if app.SourceID != "" {
			s, err := m.Store.Source(app.SourceID)
			if err != nil {
				fail(fmt.Errorf("git source: %w", err))
				return
			}
			src = &s
		}
		commit, subject, err := gitsrc.Clone(bctx, gitsrc.CloneOptions{
			App: app, Source: src, Commit: d.Commit, Dest: filepath.Join(workDir, "src"), DataDir: m.DataDir, Log: logw,
		})
		if err != nil {
			fail(err)
			return
		}
		d, _ = m.Store.UpdateDeployment(d.ID, func(x *store.Deployment) {
			x.Commit = commit
			if x.Message == "" {
				x.Message = subject
			}
		})
	} else {
		fmt.Fprintf(logw, "image source: %s\n", app.Image)
		os.MkdirAll(workDir, 0o755)
	}

	start := time.Now()
	bs := settings.Build
	if bs.MicroVMKernel == "" {
		bs.MicroVMKernel = m.DefaultKernel()
	}
	art, err := build.Build(bctx, build.Request{
		App: app, Settings: bs, SrcDir: filepath.Join(workDir, "src"),
		OutDir: m.DepDir(app.ID, d.ID), Tag: d.ID, KraftDir: filepath.Join(m.DataDir, "kraft"),
		AgentBin: m.AgentBin(bs.Arch), Log: logw,
		BuildUser: settings.Security.BuildUser, BuildkitHost: settings.Security.BuildkitHost,
	})
	if err != nil {
		fail(err)
		return
	}
	fmt.Fprintf(logw, "build finished in %s\n", time.Since(start).Round(time.Second))
	os.RemoveAll(workDir)
	releaseGate()
	release()

	d, _ = m.Store.UpdateDeployment(d.ID, func(x *store.Deployment) {
		x.Kernel, x.Initrd, x.Rootfs, x.EntryArgs = art.Kernel, art.Initrd, art.Rootfs, art.EntryArgs
		x.EnvDrive, x.Agent = art.EnvDrive, art.Agent
		if art.Image != "" {
			x.Commit = strings.TrimPrefix(art.Image, "sha256:")
			if x.Message == "" {
				x.Message = app.Image
			}
		}
		x.Status = store.DepStarting
	})
	if ctx.Err() != nil {
		fail(ctx.Err())
		return
	}

	prev := app.ActiveDeployment
	cur, _ := m.Store.App(app.ID)
	if err := m.swapReady(cur); err == nil {
		// Zero-downtime: the old VM serves until the new one is ready; on
		// failure it simply keeps running, so there is nothing to roll back.
		if err := m.swapRollout(app.ID, d.ID, logw); err != nil {
			fail(err)
			return
		}
	} else if err := m.rolloutLogged(app.ID, d.ID, logw, cur, err); err != nil {
		fmt.Fprintf(logw, "boot failed: %v\n", err)
		if prev != "" {
			fmt.Fprintf(logw, "rolling back to deployment %s\n", prev)
			if rerr := m.rollout(app.ID, prev); rerr != nil {
				fmt.Fprintf(logw, "rollback failed: %v\n", rerr)
			}
		}
		fail(err)
		return
	}
	if prev != "" && prev != d.ID {
		m.Store.UpdateDeployment(prev, func(x *store.Deployment) {
			if x.Status == store.DepRunning {
				x.Status = store.DepReplaced
			}
		})
	}
	fmt.Fprintf(logw, "✓ deployment is live\n")
	m.finish(d, store.DepRunning, "")
	m.retain(app.ID)
	m.deployEvent(app, d, true, time.Since(began), "")
}

func (m *Manager) rolloutLogged(appID, depID string, logw io.Writer, app store.App, why error) error {
	if app.Runtime.ZeroDowntime && errors.Is(why, errNoSwap) && why != errNoSwap {
		fmt.Fprintf(logw, "zero-downtime skipped: %v\n", why)
	}
	fmt.Fprintf(logw, "rolling out to %s\n", app.Net.IP)
	return m.rollout(appID, depID)
}

// rollout stops the current VM and boots the given deployment.
func (m *Manager) rollout(appID, depID string) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	if err := m.stopLocked(appID); err != nil {
		return err
	}
	if _, err := m.Store.UpdateApp(appID, func(a *store.App) {
		a.ActiveDeployment, a.Desired, a.Sleeping = depID, "running", false
	}); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.crashes, appID)
	m.mu.Unlock()
	return m.bootLocked(appID)
}

// Redeploy boots an earlier deployment's artifacts without rebuilding.
func (m *Manager) Redeploy(appID, depID string) error {
	d, err := m.Store.Deployment(depID)
	if err != nil || d.AppID != appID {
		return store.ErrNotFound
	}
	if d.Pruned || inProgress(d) || d.Kernel == "" || !artifactsExist(d) {
		return errors.New("artifacts of this deployment were pruned; trigger a new build")
	}
	cur, _ := m.Store.App(appID)
	if err := m.rollout(appID, depID); err != nil {
		return err
	}
	if cur.ActiveDeployment != depID && cur.ActiveDeployment != "" {
		m.Store.UpdateDeployment(cur.ActiveDeployment, func(x *store.Deployment) { x.Status = store.DepReplaced })
	}
	m.Store.UpdateDeployment(depID, func(x *store.Deployment) { x.Status, x.Error = store.DepRunning, "" })
	return nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func artifactsExist(d store.Deployment) bool {
	for _, p := range []string{d.Kernel, d.Initrd, d.Rootfs} {
		if p != "" && !exists(p) {
			return false
		}
	}
	return true
}

// ---------------- VM control ----------------

func (m *Manager) Start(appID string) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	if m.VMM.PID(appID) > 0 {
		return nil
	}
	if _, err := m.Store.UpdateApp(appID, func(a *store.App) { a.Desired, a.Sleeping = "running", false }); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.crashes, appID)
	m.mu.Unlock()
	return m.bootLocked(appID)
}

func (m *Manager) Stop(appID string) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	m.Store.UpdateApp(appID, func(a *store.App) { a.Desired, a.Sleeping = "stopped", false })
	err := m.stopLocked(appID)
	m.discardSnapshot(appID) // the next start is a fresh boot
	return err
}

func (m *Manager) Restart(appID string) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	if err := m.stopLocked(appID); err != nil {
		return err
	}
	m.Store.UpdateApp(appID, func(a *store.App) { a.Desired, a.Sleeping = "running", false })
	return m.bootLocked(appID)
}

func (m *Manager) stopLocked(appID string) error {
	err := m.VMM.Stop(appID, m.stopTimeout(appID))
	m.Net.DeleteTap(m.liveTap(appID))
	m.Store.UpdateApp(appID, func(a *store.App) { a.PID = 0 })
	m.mu.Lock()
	delete(m.health, appID)
	m.mu.Unlock()
	return err
}

// stopTimeout is how long a stop of the VM under key (an app id, or a
// temporary key of a zero-downtime deploy) waits for a clean shutdown.
func (m *Manager) stopTimeout(key string) time.Duration {
	if a, err := m.Store.App(key); err == nil {
		return a.Runtime.StopTimeout()
	}
	return store.DefaultStopTimeoutSec * time.Second
}

// vmSpec builds the VM description of the app's live deployment. It creates
// or grows volume files, so it must only be called while the VM is down.
func (m *Manager) vmSpec(app store.App) (vmm.Spec, error) {
	if app.ActiveDeployment == "" {
		return vmm.Spec{}, errors.New("app has no successful deployment yet")
	}
	d, err := m.Store.Deployment(app.ActiveDeployment)
	if err != nil {
		return vmm.Spec{}, err
	}
	if !artifactsExist(d) {
		return vmm.Spec{}, errors.New("the artifacts of the live deployment are missing; deploy the app again")
	}
	return m.specFor(app, d)
}

// specFor builds the VM description of deployment d for the app's current
// slot, address and configuration (the app may be a modified copy).
func (m *Manager) specFor(app store.App, d store.Deployment) (vmm.Spec, error) {
	settings := m.Store.Settings()
	volumes, err := m.prepareVolumes(app)
	if err != nil {
		return vmm.Spec{}, err
	}
	env, err := m.Store.AppEnv(app)
	if err != nil {
		return vmm.Spec{}, err
	}
	dir := m.slotDir(app.ID, app.Net.Slot)
	configHash := ""
	if d.EnvDrive && app.Kind == store.KindMicroVM {
		drive, sum, err := m.envDriveIn(app, env, dir)
		if err != nil {
			return vmm.Spec{}, err
		}
		volumes = append(volumes, drive)
		configHash = sum
	}
	withEnv := app
	withEnv.Runtime.Env = env // older deployments and unikernels: on the command line
	boot, err := BootArgs(withEnv, d, settings.Network)
	if err != nil {
		return vmm.Spec{}, err
	}
	m.VMM.SetBinary(settings.Build.FirecrackerBin)
	sec := settings.Security
	if sec.Jailer {
		m.VMM.SetJail(&vmm.Jail{Bin: sec.JailerBin, BaseDir: filepath.Join(m.DataDir, "jail"), UIDBase: sec.JailUIDBase, Cgroups: sec.JailCgroups})
	}
	vmid := ""
	if app.Net.Slot == 1 {
		vmid = vmm.VMID(app.ID) + "-b"
	}
	return vmm.Spec{
		AppID: app.ID, VMID: vmid, Kernel: d.Kernel, Initrd: d.Initrd, Rootfs: d.Rootfs, BootArgs: boot,
		VCPUs: app.Runtime.VCPUs, MemoryMB: app.Runtime.MemoryMB, Tap: slotTap(app.ID, app.Net.Slot), MAC: netmgr.MACFor(app.Net.IP),
		RateMbps: app.Net.RateMbps, SMT: app.Runtime.SMT, TrackDirty: app.Runtime.TrackDirty,
		Balloon: app.Runtime.Balloon && app.Kind == store.KindMicroVM,
		Dir:     dir, Volumes: volumes, Vsock: d.Agent && app.Kind == store.KindMicroVM, ConfigHash: configHash,
		Jailed: sec.Jailer,
	}, nil
}

// bootLocked cold-boots the live deployment. Any snapshot becomes stale.
func (m *Manager) bootLocked(appID string) error {
	app, err := m.Store.App(appID)
	if err != nil {
		return err
	}
	spec, err := m.vmSpec(app)
	if err != nil {
		return err
	}
	m.discardSnapshot(appID)
	settings := m.Store.Settings()
	if _, err := m.rotateConsole(app.ID, settings.Storage); err != nil {
		log.Printf("rotate console of %s: %v", app.Name, err)
	}
	if err := m.Net.CreateTap(spec.Tap, settings.Network); err != nil {
		return fmt.Errorf("create tap: %w", err)
	}
	pid, err := m.VMM.Start(spec)
	if err != nil {
		m.Net.DeleteTap(spec.Tap)
		return err
	}
	m.saveBootHash(appID, m.specHash(spec))
	_, err = m.Store.UpdateApp(appID, func(a *store.App) { a.PID = pid })
	m.touch(appID) // a fresh VM gets a full idle period
	return err
}

func (m *Manager) onExit(appID string, pid int, exitErr error) {
	msg := "exited"
	if exitErr != nil {
		msg = exitErr.Error()
	}
	m.Net.DeleteTap(m.liveTap(appID))
	app, err := m.Store.UpdateApp(appID, func(a *store.App) { a.PID = 0 })
	if err != nil {
		return
	}
	m.mu.Lock()
	m.lastExit[appID] = fmt.Sprintf("%s at %s", msg, time.Now().Format(time.RFC3339))
	m.mu.Unlock()
	if f, err := os.OpenFile(m.ConsoleLog(appID), os.O_WRONLY|os.O_APPEND, 0); err == nil {
		fmt.Fprintf(f, "\n=== firestarter: VM %s (pid %d) ===\n", msg, pid)
		f.Close()
	}
	policy := app.Runtime.Restart
	if policy == "" {
		policy = "on-failure"
	}
	if app.Desired != "running" || app.Sleeping || policy == "never" || (policy == "on-failure" && exitErr == nil) {
		return
	}
	// Crash-loop protection: at most 5 restarts per 5 minutes, with backoff.
	m.mu.Lock()
	now := time.Now()
	recent := []time.Time{}
	for _, t := range m.crashes[appID] {
		if now.Sub(t) < 5*time.Minute {
			recent = append(recent, t)
		}
	}
	recent = append(recent, now)
	m.crashes[appID] = recent
	m.mu.Unlock()
	if len(recent) > 5 {
		log.Printf("%s: crash loop detected, not restarting", app.Name)
		m.event(notify.Event{Kind: notify.CrashLoop, App: appRef(app), URL: "/apps/" + appID + "/console",
			Title:   app.Name + " is crash looping",
			Message: fmt.Sprintf("The VM %s; it crashed %d times in 5 minutes and is no longer restarted. Start it again once fixed.", msg, len(recent))})
		return
	}
	delay := time.Duration(1<<len(recent)) * time.Second
	log.Printf("%s: VM %s, restarting in %s", app.Name, msg, delay)
	m.event(notify.Event{Kind: notify.Crashed, App: appRef(app), URL: "/apps/" + appID + "/console",
		Title: app.Name + " crashed", Message: fmt.Sprintf("The VM %s; restarting in %s.", msg, delay)})
	time.AfterFunc(delay, func() {
		l := m.appLock(appID)
		l.Lock()
		defer l.Unlock()
		a, err := m.Store.App(appID)
		if err != nil || a.Desired != "running" || a.Sleeping || m.VMM.PID(appID) > 0 {
			return
		}
		if err := m.bootLocked(appID); err != nil {
			log.Printf("%s: restart failed: %v", a.Name, err)
		}
	})
}

// Delete stops the VM and removes all state of the app.
func (m *Manager) Delete(appID string) error {
	if err := m.Stop(appID); err != nil {
		return err
	}
	deps, _ := m.Store.Deployments(appID, 0)
	for _, d := range deps {
		m.Cancel(d.ID)
	}
	if err := m.Store.DeleteApp(appID); err != nil {
		return err
	}
	os.RemoveAll(m.AppDir(appID))
	os.Remove(filepath.Join(m.DataDir, "keys", appID))
	m.removeAppVolumes(appID)
	return m.ApplyRules()
}

// ---------------- kernel command line ----------------

// BootArgs builds the kernel command line for a deployment.
func BootArgs(app store.App, d store.Deployment, ns store.NetworkSettings) (string, error) {
	gw, p, err := netmgr.Gateway(ns.Subnet)
	if err != nil {
		return "", err
	}
	dns := ns.DNS
	if len(dns) == 0 {
		dns = []string{gw.String()}
	}
	appArgs := app.Runtime.Args
	if appArgs == "" {
		appArgs = d.EntryArgs
	}
	if app.Runtime.BootArgs != "" {
		r := strings.NewReplacer("{ip}", app.Net.IP, "{gw}", gw.String(), "{bits}", fmt.Sprint(p.Bits()),
			"{mask}", netmgr.Netmask(p.Bits()), "{dns}", dns[0], "{args}", appArgs, "{name}", app.Name)
		return r.Replace(app.Runtime.BootArgs), nil
	}
	parts := []string{}
	keys := make([]string, 0, len(app.Runtime.Env))
	for k := range app.Runtime.Env {
		keys = append(keys, k)
	}
	sortStrings(keys)
	switch app.Kind {
	case store.KindMicroVM:
		parts = append(parts, "console=ttyS0", "reboot=k", "panic=1", "pci=off", "root=/dev/vda", "rw", "init=/firestarter-init",
			fmt.Sprintf("ip=%s::%s:%s:%s:eth0:off", app.Net.IP, gw, netmgr.Netmask(p.Bits()), hostname(app.Name)),
			fmt.Sprintf("FIRESTARTER_ADDR=%s/%d", app.Net.IP, p.Bits()), "FIRESTARTER_GW="+gw.String(),
			"FIRESTARTER_DNS="+strings.Join(dns, ","), "FIRESTARTER_HOSTNAME="+hostname(app.Name))
		if len(app.Volumes) > 0 {
			parts = append(parts, "FIRESTARTER_VOLUMES="+volumesArg(app))
		}
		if d.EnvDrive {
			// Environment and secrets are on a read-only drive (envdrive.go).
			parts = append(parts, "FIRESTARTER_ENV="+envDevice(app))
		} else {
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%q", k, app.Runtime.Env[k]))
			}
		}
	default:
		parts = append(parts, fmt.Sprintf("netdev.ip=%s/%d:%s:%s", app.Net.IP, p.Bits(), gw, dns[0]))
		if d.Initrd != "" {
			// ramfs=2: a ramfs is mounted under the extracted initrd only if
			// nothing is mounted yet (Unikraft checks its whole mount list, not
			// just /). Kernels that mount their own root, such as kraft's base
			// runtime, failed to boot with ramfs=1 (always mount one).
			parts = append(parts, `vfs.fstab=[ "initrd0:/:extract::ramfs=2:" ]`)
		}
		if len(keys) > 0 {
			vars := make([]string, 0, len(keys))
			for _, k := range keys {
				vars = append(vars, fmt.Sprintf("%q", k+"="+app.Runtime.Env[k]))
			}
			parts = append(parts, "env.vars=[ "+strings.Join(vars, " ")+" ]")
		}
	}
	if app.Runtime.KernelArgs != "" {
		parts = append(parts, app.Runtime.KernelArgs)
	}
	cmdline := strings.Join(parts, " ")
	if appArgs != "" {
		cmdline += " -- " + appArgs
	}
	return cmdline, nil
}

func hostname(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// ---------------- status, health, wiring ----------------

type Status struct {
	State    string       `json:"state"` // running / stopped / sleeping / waking / crashed / unhealthy
	PID      int          `json:"pid"`
	Health   *Health      `json:"health,omitempty"`
	LastExit string       `json:"last_exit,omitempty"`
	Scale    *ScaleStatus `json:"scale,omitempty"`
}

func (m *Manager) Status(app store.App) Status {
	st := Status{PID: m.pid(app.ID)}
	m.mu.Lock()
	if h, ok := m.health[app.ID]; ok {
		st.Health = &h
	}
	st.LastExit = m.lastExit[app.ID]
	m.mu.Unlock()
	st.Scale = m.scaleStatus(app)
	switch {
	case st.Scale != nil && st.Scale.Waking:
		st.State = "waking"
	case st.PID == 0 && app.Sleeping && app.Desired == "running":
		st.State = "sleeping"
	case st.PID > 0 && st.Health != nil && !st.Health.OK:
		st.State = "unhealthy"
	case st.PID > 0:
		st.State = "running"
	case app.Desired == "running" && app.ActiveDeployment != "":
		st.State = "crashed"
	default:
		st.State = "stopped"
	}
	return st
}

func (m *Manager) Building(appID string) bool {
	deps, _ := m.Store.Deployments(appID, 5)
	for _, d := range deps {
		if d.Status == store.DepQueued || d.Status == store.DepBuilding || d.Status == store.DepStarting {
			return true
		}
	}
	return false
}

func (m *Manager) healthLoop() {
	client := &http.Client{Timeout: 4 * time.Second}
	for {
		time.Sleep(15 * time.Second)
		apps, _ := m.Store.Apps()
		for _, a := range apps {
			if a.Runtime.HealthPath == "" || a.Net.ProxyPort == 0 || m.VMM.PID(a.ID) == 0 {
				continue
			}
			h := Health{Checked: time.Now()}
			resp, err := client.Get(fmt.Sprintf("http://%s:%d/%s", a.Net.IP, a.Net.ProxyPort, strings.TrimPrefix(a.Runtime.HealthPath, "/")))
			if err != nil {
				h.Error = err.Error()
			} else {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				h.OK = resp.StatusCode < 400
				if !h.OK {
					h.Error = resp.Status
				}
			}
			m.mu.Lock()
			m.health[a.ID] = h
			m.mu.Unlock()
			m.healthEvent(a, h)
		}
	}
}

// Routes returns the reverse-proxy table (domain -> guest address).
func (m *Manager) Routes() map[string]proxy.Route {
	apps, _ := m.Store.Apps()
	out := map[string]proxy.Route{}
	for _, a := range apps {
		if a.Net.ProxyPort == 0 || a.Net.IP == "" {
			continue
		}
		for _, d := range a.Net.Domains {
			d = strings.ToLower(strings.TrimSpace(d))
			if d != "" {
				out[d] = proxy.Route{Target: fmt.Sprintf("%s:%d", a.Net.IP, a.Net.ProxyPort), AppID: a.ID, Port: a.Net.ProxyPort}
			}
		}
	}
	return out
}

// Targets lists running VMs for the monitor.
func (m *Manager) Targets() []monitor.Target {
	out := []monitor.Target{}
	for id, pid := range m.VMM.Running() {
		a, err := m.Store.App(id)
		if err != nil {
			continue
		}
		out = append(out, monitor.Target{AppID: id, PID: pid, Tap: slotTap(id, a.Net.Slot), MemoryMB: a.Runtime.MemoryMB})
	}
	return out
}

// tsWriter prefixes each line with a timestamp.
type tsWriter struct {
	mu  sync.Mutex
	w   io.Writer
	mid bool
}

func (t *tsWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		if !t.mid {
			fmt.Fprintf(t.w, "[%s] ", time.Now().Format("15:04:05"))
		}
		i := indexByte(p, '\n')
		if i < 0 {
			t.w.Write(p)
			t.mid = true
			break
		}
		t.w.Write(p[:i+1])
		t.mid = false
		p = p[i+1:]
	}
	return n, nil
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}
