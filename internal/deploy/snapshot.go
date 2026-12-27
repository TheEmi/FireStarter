package deploy

// Suspend and resume for scale to zero.
//
// Sleeping in "suspend" mode pauses the VM, writes a full Firecracker snapshot
// (device state + guest memory) to <app>/snapshot/<gen>.{state,mem} and ends
// the process. Waking starts a new Firecracker process and loads the snapshot:
// the guest continues where it was paused, with its memory, open files and
// warm caches, instead of booting.
//
// A snapshot is only valid for exactly the VM it was taken from. The hash of
// the spec the VM was booted with (deployment artifacts, vCPUs, memory, drives
// and their sizes, network device, kernel command line, Firecracker version)
// is stored with it; if the app's current spec hashes differently, or loading
// fails, or the guest does not answer after the restore, FireStarter falls
// back to a cold boot and drops the snapshot.
//
// The guest's disks keep being written while it runs, so a snapshot is used
// at most once: after a resume it is marked consumed (the running Firecracker
// still maps the memory file, so the files stay until the next sleep or stop),
// and any cold boot discards it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"firestarter/internal/storage"
	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

type snapshotMeta struct {
	Gen         string    `json:"gen"`
	Hash        string    `json:"hash"`
	Deployment  string    `json:"deployment"`
	Firecracker string    `json:"firecracker"`
	MemoryMB    int       `json:"memory_mb"`
	Bytes       int64     `json:"bytes"` // allocated on the host
	TookMS      int64     `json:"took_ms"`
	CreatedAt   time.Time `json:"created_at"`
	Consumed    bool      `json:"consumed"` // already resumed once
}

// SnapshotInfo is reported in the app status.
type SnapshotInfo struct {
	Bytes     int64     `json:"bytes"`
	TookMS    int64     `json:"took_ms"`
	CreatedAt time.Time `json:"created_at"`
	Consumed  bool      `json:"consumed"`
}

func (m *Manager) SnapshotDir(appID string) string { return filepath.Join(m.AppDir(appID), "snapshot") }
func (m *Manager) snapMetaPath(appID string) string {
	return filepath.Join(m.SnapshotDir(appID), "snapshot.json")
}
func (m *Manager) snapFiles(appID, gen string) (state, mem string) {
	d := m.SnapshotDir(appID)
	return filepath.Join(d, gen+".state"), filepath.Join(d, gen+".mem")
}
func (m *Manager) bootHashPath(appID string) string {
	return filepath.Join(m.RunDir(appID), "boot.hash")
}

func (m *Manager) readSnapshot(appID string) (snapshotMeta, bool) {
	var meta snapshotMeta
	raw, err := os.ReadFile(m.snapMetaPath(appID))
	if err != nil || json.Unmarshal(raw, &meta) != nil || meta.Gen == "" {
		return meta, false
	}
	return meta, true
}

func (m *Manager) writeSnapshot(appID string, meta snapshotMeta) error {
	raw, _ := json.MarshalIndent(meta, "", "  ")
	tmp := m.snapMetaPath(appID) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.snapMetaPath(appID))
}

// discardSnapshot removes all snapshot files of the app. Removing a memory
// file still mapped by a running Firecracker is safe: it keeps the inode.
func (m *Manager) discardSnapshot(appID string) {
	os.RemoveAll(m.SnapshotDir(appID))
}

// pruneSnapshots removes the files of every generation but keep.
func (m *Manager) pruneSnapshots(appID, keep string) {
	entries, _ := os.ReadDir(m.SnapshotDir(appID))
	for _, e := range entries {
		name := e.Name()
		if name == "snapshot.json" || strings.HasPrefix(name, keep+".") {
			continue
		}
		os.Remove(filepath.Join(m.SnapshotDir(appID), name))
	}
}

func (m *Manager) saveBootHash(appID, hash string) {
	os.MkdirAll(m.RunDir(appID), 0o755)
	os.WriteFile(m.bootHashPath(appID), []byte(hash), 0o644)
}

func (m *Manager) bootHash(appID string) string {
	raw, _ := os.ReadFile(m.bootHashPath(appID))
	return strings.TrimSpace(string(raw))
}

// specHash identifies everything a snapshot depends on.
func (m *Manager) specHash(s vmm.Spec) string {
	type file struct {
		Path string
		Size int64
		RO   bool
	}
	size := func(p string) int64 {
		if fi, err := os.Stat(p); err == nil {
			return fi.Size()
		}
		return -1
	}
	drives := []file{}
	if s.Rootfs != "" {
		drives = append(drives, file{s.Rootfs, size(s.Rootfs), false})
	}
	for _, d := range s.Volumes {
		drives = append(drives, file{d.ID + ":" + d.Path, size(d.Path), d.ReadOnly})
	}
	fields := map[string]any{
		"kernel": s.Kernel, "kernel_size": size(s.Kernel), "initrd": s.Initrd, "initrd_size": size(s.Initrd),
		"boot_args": s.BootArgs, "vcpus": s.VCPUs, "memory": s.MemoryMB, "smt": s.SMT, "track_dirty": s.TrackDirty,
		"tap": s.Tap, "mac": s.MAC, "rate": s.RateMbps, "drives": drives, "firecracker": m.fcVersion(),
	}
	if s.Balloon { // only when set, so snapshots taken before the option existed stay valid
		fields["balloon"] = true
	}
	if s.Vsock {
		fields["vsock"] = true
	}
	if s.Jailed { // jailed snapshots name in-jail paths
		fields["jailed"] = true
	}
	if s.ConfigHash != "" {
		fields["config"] = s.ConfigHash
	}
	raw, _ := json.Marshal(fields)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// suspendLocked puts the app to sleep: a snapshot in suspend mode, a plain
// shutdown in stop mode or when a snapshot is not possible.
func (m *Manager) suspendLocked(appID string) error {
	app, err := m.Store.App(appID)
	if err != nil {
		return err
	}
	if !app.Runtime.Scale.Suspend() {
		m.discardSnapshot(appID)
		return m.stopFn(appID)
	}
	fallback := func(reason string) error {
		m.noteSnapshot(appID, "stopped instead of suspending: "+reason)
		log.Printf("%s: %s; shutting down instead of suspending", app.Name, reason)
		m.discardSnapshot(appID)
		return m.stopFn(appID)
	}
	hash := m.bootHash(appID)
	if hash == "" {
		return fallback("no record of how the running VM was booted (started by an older version)")
	}
	settings := m.Store.Settings()
	need := uint64(app.Runtime.MemoryMB)<<20 + 32<<20 + uint64(max(0, settings.Storage.MinFreeGB))<<30
	if free, _ := storage.Free(m.DataDir); free > 0 && free < need {
		return fallback(fmt.Sprintf("not enough free disk for a %d MiB memory snapshot", app.Runtime.MemoryMB))
	}
	if err := os.MkdirAll(m.SnapshotDir(appID), 0o700); err != nil {
		return fallback(err.Error())
	}
	gen := store.NewID()
	state, mem := m.snapFiles(appID, gen)
	start := time.Now()
	if err := m.snapshotVM(appID, state, mem); err != nil {
		os.Remove(state)
		os.Remove(mem)
		return fallback(err.Error())
	}
	took := time.Since(start)
	// Firecracker writes every page, zeros included; untouched memory and
	// pages a balloon returned would otherwise cost disk. Failing here only
	// costs space, the snapshot is still good.
	if _, err := storage.PunchZeros(mem); err != nil {
		log.Printf("%s: %v; the snapshot keeps its full size", app.Name, err)
	}
	// The process is gone; clean up like stopLocked does.
	m.Net.DeleteTap(m.liveTap(appID))
	m.Store.UpdateApp(appID, func(a *store.App) { a.PID = 0 })
	m.mu.Lock()
	delete(m.health, appID)
	m.mu.Unlock()

	meta := snapshotMeta{
		Gen: gen, Hash: hash, Deployment: app.ActiveDeployment, Firecracker: m.fcVersion(),
		MemoryMB: app.Runtime.MemoryMB, Bytes: storage.Allocated(state) + storage.Allocated(mem),
		TookMS: took.Milliseconds(), CreatedAt: time.Now(),
	}
	if err := m.writeSnapshot(appID, meta); err != nil {
		m.discardSnapshot(appID)
		return fmt.Errorf("save snapshot record: %w", err)
	}
	m.pruneSnapshots(appID, gen)
	m.noteSnapshot(appID, "")
	log.Printf("%s suspended (%s snapshot in %s)", app.Name, human(meta.Bytes), took.Round(time.Millisecond))
	return nil
}

// resumeLocked wakes a sleeping app from its snapshot, or cold-boots it when
// there is no usable snapshot. It reports which of the two happened.
func (m *Manager) resumeLocked(appID string) (string, error) {
	app, err := m.Store.App(appID)
	if err != nil {
		return "", err
	}
	meta, ok := m.readSnapshot(appID)
	if !ok || meta.Consumed {
		return "boot", m.bootFn(appID)
	}
	spec, err := m.vmSpec(app)
	if err != nil {
		return "", err
	}
	state, mem := m.snapFiles(appID, meta.Gen)
	reason := ""
	switch {
	case meta.Hash != m.specHash(spec):
		reason = "the deployment, configuration or Firecracker version changed since the snapshot"
	case !exists(state) || !exists(mem):
		reason = "snapshot files are missing"
	}
	if reason == "" {
		start := time.Now()
		if err := m.restore(app, spec, state, mem); err != nil {
			reason = err.Error()
		} else {
			meta.Consumed = true
			m.writeSnapshot(appID, meta)
			m.saveBootHash(appID, meta.Hash)
			m.noteSnapshot(appID, "")
			log.Printf("%s resumed from snapshot in %s", app.Name, time.Since(start).Round(time.Millisecond))
			return "resume", nil
		}
	}
	m.noteSnapshot(appID, "cold boot instead of resume: "+reason)
	log.Printf("%s: %s; cold booting", app.Name, reason)
	m.discardSnapshot(appID)
	return "boot", m.bootFn(appID)
}

// restore loads the snapshot and checks that the guest answers.
func (m *Manager) restore(app store.App, spec vmm.Spec, state, mem string) error {
	settings := m.Store.Settings()
	if _, err := m.rotateConsole(app.ID, settings.Storage); err != nil {
		log.Printf("rotate console of %s: %v", app.Name, err)
	}
	if err := m.createTap(spec.Tap, settings.Network); err != nil {
		return fmt.Errorf("create tap: %w", err)
	}
	pid, err := m.restoreVM(spec, state, mem)
	if err != nil {
		m.Net.DeleteTap(spec.Tap)
		return err
	}
	m.Store.UpdateApp(app.ID, func(a *store.App) { a.PID = pid })
	m.touch(app.ID)
	// A restored guest was serving before it slept, so it should answer at
	// once. If it does not (e.g. a kernel that does not survive snapshots),
	// a cold boot is the better outcome than a hung app.
	if port := primaryPort(app); port > 0 {
		wait := min(5*time.Second, app.Runtime.Scale.WakeTimeout())
		if err := probe(app.Net.IP, port, wait); err != nil {
			m.stopFn(app.ID)
			return fmt.Errorf("the guest did not answer on port %d within %s after the restore", port, wait)
		}
	}
	return nil
}

// primaryPort is the guest port used to check a restored VM.
func primaryPort(app store.App) int {
	if app.Net.ProxyPort > 0 {
		return app.Net.ProxyPort
	}
	for _, p := range app.Net.Ports {
		if p.Proto != "udp" && p.GuestPort > 0 {
			return p.GuestPort
		}
	}
	return 0
}

func probe(ip string, port int, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	var d net.Dialer
	for {
		c, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			c.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (m *Manager) fcVersion() string {
	if m.versionFn != nil {
		return m.versionFn()
	}
	return m.VMM.Version()
}

// noteSnapshot records why the last sleep or wake did not use a snapshot.
func (m *Manager) noteSnapshot(appID, note string) {
	m.mu.Lock()
	m.scaleLocked(appID).snapNote = note
	m.mu.Unlock()
}

func (m *Manager) snapshotInfo(appID string) *SnapshotInfo {
	meta, ok := m.readSnapshot(appID)
	if !ok {
		return nil
	}
	return &SnapshotInfo{Bytes: meta.Bytes, TookMS: meta.TookMS, CreatedAt: meta.CreatedAt, Consumed: meta.Consumed}
}
