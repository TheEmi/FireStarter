package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"firestarter/internal/netmgr"
	"firestarter/internal/store"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "firestarter.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st, dir, netmgr.New())
}

// mkDep creates a deployment record with artifacts on disk.
func mkDep(t *testing.T, m *Manager, appID string, age int, status store.DeployStatus) store.Deployment {
	d := store.Deployment{ID: store.NewID(), AppID: appID, Status: status, CreatedAt: time.Now().Add(-time.Duration(age) * time.Minute)}
	dir := m.DepDir(appID, d.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "kernel"), []byte("k"), 0o644)
	os.WriteFile(filepath.Join(dir, "build.log"), []byte("log"), 0o644)
	d.Kernel = filepath.Join(dir, "kernel")
	m.Store.PutDeployment(d)
	return d
}

func TestRetention(t *testing.T) {
	m := testManager(t)
	st := m.Store.Settings()
	st.Storage.KeepDeployments, st.Storage.HistoryKeep = 2, 6
	m.Store.SaveSettings(st)
	app := store.App{ID: "app1", Name: "a"}
	// newest first: live, replaced x4, failed, cancelled, building
	live := mkDep(t, m, app.ID, 1, store.DepRunning)
	r1 := mkDep(t, m, app.ID, 2, store.DepReplaced)
	failed := mkDep(t, m, app.ID, 3, store.DepFailed)
	r2 := mkDep(t, m, app.ID, 4, store.DepReplaced)
	r3 := mkDep(t, m, app.ID, 5, store.DepReplaced)
	cancelled := mkDep(t, m, app.ID, 6, store.DepCancelled)
	r4 := mkDep(t, m, app.ID, 7, store.DepReplaced)
	building := mkDep(t, m, app.ID, 8, store.DepBuilding)
	app.ActiveDeployment = live.ID
	m.Store.PutApp(app)

	m.retain(app.ID)

	has := func(d store.Deployment) bool { return m.hasArtifacts(app.ID, d.ID) }
	if !has(live) || !has(r1) || !has(r2) {
		t.Error("live deployment or the 2 newest older ones lost their artifacts")
	}
	if has(r3) || has(failed) {
		t.Error("artifacts beyond the retention count or of failed deployments were kept")
	}
	if !has(building) {
		t.Error("in-flight deployment was pruned")
	}
	if d, _ := m.Store.Deployment(r3.ID); !d.Pruned {
		t.Error("pruned deployment not marked")
	}
	if !exists(m.BuildLog(app.ID, r3.ID)) {
		t.Error("build log of a pruned deployment was removed")
	}
	// history: 6 records kept; cancelled (6th) kept, r4 (7th) removed, building (8th) kept.
	if _, err := m.Store.Deployment(r4.ID); err == nil || exists(m.DepDir(app.ID, r4.ID)) {
		t.Error("deployment beyond history limit kept")
	}
	if _, err := m.Store.Deployment(cancelled.ID); err != nil {
		t.Error("deployment within history limit removed")
	}
	if _, err := m.Store.Deployment(building.ID); err != nil {
		t.Error("in-flight deployment record removed")
	}
	if err := m.Redeploy(app.ID, r3.ID); err == nil || !strings.Contains(err.Error(), "pruned") {
		t.Errorf("redeploy of pruned deployment: %v", err)
	}
}

func TestVolumeLimits(t *testing.T) {
	m := testManager(t)
	st := m.Store.Settings()
	st.Storage.MaxVolumeGB, st.Storage.MaxVolumesPerApp, st.Storage.VolumeQuotaGB, st.Storage.MinFreeGB = 1, 2, 1, 0
	m.Store.SaveSettings(st)
	app := store.App{ID: "app2", Name: "db", Kind: store.KindMicroVM}
	m.Store.PutApp(app)

	bad := []store.Volume{
		{Name: "x", SizeMB: 64, MountPath: "data"},
		{Name: "x", SizeMB: 64, MountPath: "/proc/x"},
		{Name: "x", SizeMB: 64, MountPath: "/"},
		{Name: "x", SizeMB: 64, MountPath: "/a b"},
		{Name: "x", SizeMB: 8, MountPath: "/data"},
		{Name: "x", SizeMB: 2048, MountPath: "/data"},
		{Name: "", SizeMB: 64, MountPath: "/data"},
	}
	for _, v := range bad {
		if _, _, err := m.AddVolume(app.ID, v); err == nil {
			t.Errorf("accepted %+v", v)
		}
	}
	v1, _, err := m.AddVolume(app.ID, store.Volume{Name: "data", SizeMB: 600, MountPath: "/var/lib/data"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.AddVolume(app.ID, store.Volume{Name: "other", SizeMB: 64, MountPath: "/var/lib/data/"}); err == nil {
		t.Error("duplicate mount path accepted")
	}
	if _, _, err := m.AddVolume(app.ID, store.Volume{Name: "big", SizeMB: 500, MountPath: "/big"}); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Errorf("quota not enforced: %v", err)
	}
	if _, _, err := m.AddVolume(app.ID, store.Volume{Name: "c", SizeMB: 64, MountPath: "/c"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.AddVolume(app.ID, store.Volume{Name: "d", SizeMB: 64, MountPath: "/d"}); err == nil {
		t.Error("per-app volume limit not enforced")
	}
	if _, _, err := m.UpdateVolume(app.ID, v1.ID, store.Volume{SizeMB: 100}); err == nil {
		t.Error("shrink accepted")
	}
	if _, _, err := m.UpdateVolume(app.ID, v1.ID, store.Volume{SizeMB: 1000}); err == nil {
		t.Error("growth past quota accepted")
	}
	if _, _, err := m.UpdateVolume(app.ID, v1.ID, store.Volume{SizeMB: 700}); err != nil {
		t.Fatal(err)
	}
	a, _ := m.Store.App(app.ID)
	if got := volumesArg(a); got != "vdb:/var/lib/data:rw;vdc:/c:rw" {
		t.Errorf("FIRESTARTER_VOLUMES=%q", got)
	}
	drives, err := m.prepareVolumes(a)
	if err != nil || len(drives) != 2 || drives[0].ID != "vol_"+v1.ID {
		t.Fatalf("drives %+v %v", drives, err)
	}
	if err := m.DeleteVolume(app.ID, v1.ID); err != nil {
		t.Fatal(err)
	}
	if exists(m.VolumePath(app.ID, v1.ID)) {
		t.Error("volume file kept after delete")
	}
	ns := store.NetworkSettings{Subnet: "10.88.0.0/24"}
	a, _ = m.Store.App(app.ID)
	a.Net.IP = "10.88.0.4"
	args, _ := BootArgs(a, store.Deployment{}, ns)
	if !strings.Contains(args, "FIRESTARTER_VOLUMES=vdb:/c:rw") {
		t.Errorf("boot args %q", args)
	}
}
