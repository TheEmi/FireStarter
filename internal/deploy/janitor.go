package deploy

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"firestarter/internal/storage"
	"firestarter/internal/store"
)

// ---------------- retention ----------------

var artifactNames = []string{"kernel", "initrd", "rootfs.ext4", "rootfs.d", "runtime"}

func (m *Manager) hasArtifacts(appID, depID string) bool {
	dir := m.DepDir(appID, depID)
	for _, n := range artifactNames {
		if exists(filepath.Join(dir, n)) {
			return true
		}
	}
	return false
}

// dropArtifacts deletes the bootable files of a deployment, keeping its build log.
func (m *Manager) dropArtifacts(appID, depID string) int64 {
	dir := m.DepDir(appID, depID)
	var freed int64
	for _, n := range artifactNames {
		p := filepath.Join(dir, n)
		freed += storage.DirSize(p) + storage.Allocated(p)
		os.RemoveAll(p)
	}
	m.Store.UpdateDeployment(depID, func(d *store.Deployment) { d.Pruned = true })
	return freed
}

func inProgress(d store.Deployment) bool {
	return d.Status == store.DepQueued || d.Status == store.DepBuilding || d.Status == store.DepStarting
}

// retain applies the retention policy of one app:
//   - the live deployment and in-flight ones are never touched;
//   - artifacts are kept for the newest KeepDeployments successful older deployments;
//   - failed/cancelled deployments lose their artifacts immediately;
//   - only the newest HistoryKeep records (and build logs) are kept.
func (m *Manager) retain(appID string) (freed int64, actions []string) {
	st := m.Store.Settings().Storage
	app, err := m.Store.App(appID)
	if err != nil {
		return 0, nil
	}
	deps, _ := m.Store.Deployments(appID, 0) // newest first
	kept, records := 0, 0
	for _, d := range deps {
		records++
		if d.ID == app.ActiveDeployment || inProgress(d) {
			continue
		}
		if m.hasArtifacts(appID, d.ID) {
			usable := d.Status == store.DepRunning || d.Status == store.DepReplaced
			if usable && kept < max(0, st.KeepDeployments) {
				kept++
			} else {
				n := m.dropArtifacts(appID, d.ID)
				freed += n
				actions = append(actions, fmt.Sprintf("%s: pruned artifacts of deployment %s (%s)", app.Name, d.ID, human(n)))
			}
		}
		if st.HistoryKeep > 0 && records > st.HistoryKeep {
			dir := m.DepDir(appID, d.ID)
			n := storage.DirSize(dir)
			os.RemoveAll(dir)
			m.Store.DeleteDeployment(d.ID)
			freed += n
			actions = append(actions, fmt.Sprintf("%s: removed deployment record %s", app.Name, d.ID))
		}
	}
	return freed, actions
}

// ---------------- usage accounting ----------------

type AppUsage struct {
	Artifacts   int64 `json:"artifacts"`
	BuildLogs   int64 `json:"build_logs"`
	ConsoleLogs int64 `json:"console_logs"`
	VolumesUsed int64 `json:"volumes_used"` // allocated on the host
	VolumesSize int64 `json:"volumes_size"` // provisioned
	Snapshots   int64 `json:"snapshots"`    // scale-to-zero memory snapshots
	Total       int64 `json:"total"`
}

type Usage struct {
	Time        time.Time           `json:"time"`
	DiskTotal   uint64              `json:"disk_total"`
	DiskFree    uint64              `json:"disk_free"`
	Apps        map[string]AppUsage `json:"apps"`
	Volumes     int64               `json:"volumes"`
	VolumesSize int64               `json:"volumes_size"`
	Deployments int64               `json:"deployments"`
	Snapshots   int64               `json:"snapshots"`
	Logs        int64               `json:"logs"`
	KraftCache  int64               `json:"kraft_cache"`
	Builds      int64               `json:"builds"`
	Database    int64               `json:"database"`
	Other       int64               `json:"other"`
	DockerCache string              `json:"docker_cache"` // as reported by docker, "" if unavailable
}

type CleanupReport struct {
	Time    time.Time `json:"time"`
	Trigger string    `json:"trigger"`
	Freed   int64     `json:"freed"`
	Actions []string  `json:"actions"`
	Skipped []string  `json:"skipped"`
	Errors  []string  `json:"errors"`
}

type janitorState struct {
	mu        sync.Mutex
	running   sync.Mutex
	usage     *Usage
	report    *CleanupReport
	lastClean time.Time
}

func (m *Manager) Usage() *Usage {
	m.jan.mu.Lock()
	defer m.jan.mu.Unlock()
	return m.jan.usage
}

func (m *Manager) LastCleanup() *CleanupReport {
	m.jan.mu.Lock()
	defer m.jan.mu.Unlock()
	return m.jan.report
}

func (m *Manager) AppUsage(appID string) *AppUsage {
	u := m.Usage()
	if u == nil {
		return nil
	}
	if a, ok := u.Apps[appID]; ok {
		return &a
	}
	return nil
}

// RefreshUsage walks the data directory and records how space is used.
func (m *Manager) RefreshUsage() *Usage {
	u := &Usage{Time: time.Now(), Apps: map[string]AppUsage{}}
	u.DiskFree, u.DiskTotal = storage.Free(m.DataDir)
	apps, _ := m.Store.Apps()
	for _, a := range apps {
		var au AppUsage
		deps, _ := os.ReadDir(filepath.Join(m.AppDir(a.ID), "deployments"))
		for _, d := range deps {
			dir := m.DepDir(a.ID, d.Name())
			logSize := storage.Allocated(filepath.Join(dir, "build.log"))
			au.BuildLogs += logSize
			au.Artifacts += storage.DirSize(dir) - logSize
		}
		au.ConsoleLogs = storage.Allocated(m.ConsoleLog(a.ID)) + storage.Allocated(m.ConsoleLog(a.ID)+".1")
		for _, v := range a.Volumes {
			au.VolumesUsed += storage.Allocated(m.VolumePath(a.ID, v.ID))
			au.VolumesSize += int64(v.SizeMB) * storage.MiB
		}
		au.Snapshots = storage.DirSize(m.SnapshotDir(a.ID))
		au.Total = au.Artifacts + au.BuildLogs + au.ConsoleLogs + au.VolumesUsed + au.Snapshots
		u.Apps[a.ID] = au
		u.Volumes += au.VolumesUsed
		u.VolumesSize += au.VolumesSize
		u.Deployments += au.Artifacts
		u.Snapshots += au.Snapshots
		u.Logs += au.BuildLogs + au.ConsoleLogs
	}
	u.KraftCache = storage.DirSize(filepath.Join(m.DataDir, "kraft"))
	u.Builds = storage.DirSize(filepath.Join(m.DataDir, "builds"))
	for _, f := range []string{"firestarter.db", "firestarter.db-wal", "firestarter.db-shm"} {
		u.Database += storage.Allocated(filepath.Join(m.DataDir, f))
	}
	total := storage.DirSize(m.DataDir)
	u.Other = max(0, total-u.Volumes-u.Deployments-u.Snapshots-u.Logs-u.KraftCache-u.Builds-u.Database)
	u.DockerCache = dockerBuildCache(m.Store.Settings().Build.DockerBin)
	m.jan.mu.Lock()
	m.jan.usage = u
	m.jan.mu.Unlock()
	return u
}

func dockerBuildCache(docker string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, docker, "system", "df", "--format", "{{.Type}}\t{{.Size}}\t{{.Reclaimable}}").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 3 && f[0] == "Build Cache" {
			return f[1] + " (" + f[2] + " reclaimable)"
		}
	}
	return ""
}

// ---------------- cleanup ----------------

// Cleanup runs every maintenance task and reports what it did. Cache pruning
// needs exclusive access to the build pipeline; when wait is false and builds
// are running, those steps are skipped instead of waiting.
func (m *Manager) Cleanup(trigger string, wait bool) *CleanupReport {
	m.jan.running.Lock()
	defer m.jan.running.Unlock()
	rep := &CleanupReport{Time: time.Now(), Trigger: trigger, Actions: []string{}, Skipped: []string{}, Errors: []string{}}
	freeBefore, _ := storage.Free(m.DataDir)
	settings := m.Store.Settings()
	st := settings.Storage

	apps, _ := m.Store.Apps()
	known := map[string]bool{}
	for _, a := range apps {
		known[a.ID] = true
		_, acts := m.retain(a.ID)
		rep.Actions = append(rep.Actions, acts...)
		if n, err := m.rotateConsole(a.ID, st); err != nil {
			rep.Errors = append(rep.Errors, err.Error())
		} else if n {
			rep.Actions = append(rep.Actions, a.Name+": rotated console log")
		}
	}

	// Leftovers of deleted apps (volumes are reported, never deleted implicitly).
	if ents, err := os.ReadDir(filepath.Join(m.DataDir, "apps")); err == nil {
		for _, e := range ents {
			if !known[e.Name()] {
				os.RemoveAll(filepath.Join(m.DataDir, "apps", e.Name()))
				os.Remove(filepath.Join(m.DataDir, "keys", e.Name()))
				rep.Actions = append(rep.Actions, "removed files of deleted app "+e.Name())
			}
		}
	}
	if ents, err := os.ReadDir(filepath.Join(m.DataDir, "volumes")); err == nil {
		for _, e := range ents {
			if !known[e.Name()] {
				rep.Skipped = append(rep.Skipped, fmt.Sprintf("volumes of unknown app %s kept in %s — delete them by hand if unneeded", e.Name(), filepath.Join(m.DataDir, "volumes", e.Name())))
			}
		}
	}

	// Steps below must not run concurrently with builds.
	locked := false
	if wait {
		m.gate.Lock()
		locked = true
	} else {
		locked = m.gate.TryLock()
	}
	if !locked {
		rep.Skipped = append(rep.Skipped, "build workspace, image and cache pruning: builds are running")
	} else {
		m.cleanupExclusive(settings, rep)
		m.gate.Unlock()
	}

	freeAfter, _ := storage.Free(m.DataDir)
	if freeAfter > freeBefore {
		rep.Freed = int64(freeAfter - freeBefore)
	}
	m.jan.mu.Lock()
	m.jan.report = rep
	m.jan.lastClean = time.Now()
	m.jan.mu.Unlock()
	m.RefreshUsage()
	return rep
}

func (m *Manager) cleanupExclusive(settings store.Settings, rep *CleanupReport) {
	st := settings.Storage
	// Build workspaces of builds that are no longer running.
	if ents, err := os.ReadDir(filepath.Join(m.DataDir, "builds")); err == nil {
		for _, e := range ents {
			p := filepath.Join(m.DataDir, "builds", e.Name())
			n := storage.DirSize(p)
			os.RemoveAll(p)
			rep.Actions = append(rep.Actions, fmt.Sprintf("removed stale build workspace %s (%s)", e.Name(), human(n)))
		}
	}
	docker := settings.Build.DockerBin
	if _, err := exec.LookPath(docker); err == nil {
		// Images left behind by interrupted microVM builds.
		// (watcher/* is the prefix from before the rename to FireStarter.)
		if out, err := exec.Command(docker, "images", "-q", "--filter", "reference=firestarter/*", "--filter", "reference=watcher/*").Output(); err == nil {
			ids := strings.Fields(string(out))
			if len(ids) > 0 {
				exec.Command(docker, append([]string{"rmi", "-f"}, ids...)...).Run()
				rep.Actions = append(rep.Actions, fmt.Sprintf("removed %d leftover build image(s)", len(ids)))
			}
		}
		if st.DockerCacheMaxGB > 0 {
			limit := fmt.Sprintf("%dgb", st.DockerCacheMaxGB)
			out, err := exec.Command(docker, "builder", "prune", "-f", "--max-used-space", limit).CombinedOutput()
			if err != nil && strings.Contains(string(out), "unknown flag") { // Docker < 28
				out, err = exec.Command(docker, "builder", "prune", "-f", "--keep-storage", limit).CombinedOutput()
			}
			if err != nil {
				rep.Errors = append(rep.Errors, "docker builder prune: "+strings.TrimSpace(string(out)))
			} else if s := lastLine(string(out)); s != "" {
				rep.Actions = append(rep.Actions, "docker build cache capped at "+limit+": "+s)
			}
		}
	}
	if st.KraftCacheMaxGB > 0 {
		dir := filepath.Join(m.DataDir, "kraft")
		if n := storage.DirSize(dir); n > int64(st.KraftCacheMaxGB)<<30 {
			// The cache is re-populated on demand; drop it whole rather than guess LRU.
			os.RemoveAll(filepath.Join(dir, "runtime"))
			os.RemoveAll(filepath.Join(dir, "sources"))
			os.RemoveAll(filepath.Join(dir, "manifests"))
			rep.Actions = append(rep.Actions, fmt.Sprintf("cleared kraft cache (%s > %d GiB)", human(n), st.KraftCacheMaxGB))
		}
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (m *Manager) rotateConsole(appID string, st store.StorageSettings) (bool, error) {
	maxMB := st.ConsoleLogMaxMB
	if maxMB <= 0 {
		maxMB = 20
	}
	return storage.RotateCopyTruncate(m.ConsoleLog(appID), int64(maxMB)*storage.MiB)
}

// ensureSpace is the pre-build guard: below the free-space floor it runs a
// cleanup, and fails the build if that was not enough.
func (m *Manager) ensureSpace(logw io.Writer) error {
	st := m.Store.Settings().Storage
	if st.MinFreeGB <= 0 {
		return nil
	}
	need := uint64(st.MinFreeGB) << 30
	free, _ := storage.Free(m.DataDir)
	if free >= need {
		return nil
	}
	fmt.Fprintf(logw, "low disk space (%s free, %d GiB required): running cleanup\n", human(int64(free)), st.MinFreeGB)
	rep := m.Cleanup("low disk space before build", false)
	fmt.Fprintf(logw, "cleanup freed %s\n", human(rep.Freed))
	free, _ = storage.Free(m.DataDir)
	if free < need {
		return fmt.Errorf("not enough free disk space: %s free, %d GiB required (Settings → Storage → minimum free space)", human(int64(free)), st.MinFreeGB)
	}
	return nil
}

// janitorLoop rotates console logs every minute, refreshes usage every five
// minutes and runs a full cleanup at the configured interval.
func (m *Manager) janitorLoop() {
	m.RefreshUsage()
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	n := 0
	for range tick.C {
		n++
		st := m.Store.Settings().Storage
		for id := range m.VMM.Running() {
			if _, err := m.rotateConsole(id, st); err != nil {
				log.Printf("rotate console of %s: %v", id, err)
			}
		}
		interval := time.Duration(max(5, st.CleanupIntervalMin)) * time.Minute
		m.jan.mu.Lock()
		due := time.Since(m.jan.lastClean) >= interval
		m.jan.mu.Unlock()
		if due {
			rep := m.Cleanup("scheduled", false)
			if len(rep.Actions) > 0 || len(rep.Errors) > 0 {
				log.Printf("cleanup: freed %s, %d actions, %d errors", human(rep.Freed), len(rep.Actions), len(rep.Errors))
			}
		} else if n%5 == 0 {
			m.RefreshUsage()
		}
		if n%5 == 0 {
			m.checkDisk()
		}
	}
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
