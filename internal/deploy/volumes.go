package deploy

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"firestarter/internal/storage"
	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

const minVolumeMB = 16

func (m *Manager) VolumePath(appID, volID string) string {
	return storage.VolumePath(m.DataDir, appID, volID)
}

// VolumeDevice is the guest block device of the i-th volume of a Linux microVM
// (the root disk is vda). Unikernels have no root disk, so volumes start at vda.
func VolumeDevice(kind store.AppKind, i int) string {
	if kind == store.KindMicroVM {
		i++
	}
	return "vd" + string(rune('a'+i))
}

var reservedMounts = []string{"/", "/proc", "/sys", "/dev", "/run", "/tmp", "/bin", "/sbin", "/lib", "/usr", "/etc"}

func validMountPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, " \t:;,\"'\\$`") {
		return fmt.Errorf("mount path %q must be absolute and contain no spaces or :;,\"'\\$` characters", p)
	}
	clean := path.Clean(p)
	for _, r := range reservedMounts {
		if clean == r {
			return fmt.Errorf("cannot mount a volume on %s", clean)
		}
	}
	for _, r := range []string{"/proc/", "/sys/", "/dev/"} {
		if strings.HasPrefix(clean, r) {
			return fmt.Errorf("cannot mount a volume below %s", r)
		}
	}
	return nil
}

// provisionedMB sums the configured size of every volume on the host, skipping one volume.
func (m *Manager) provisionedMB(skipVol string) int {
	apps, _ := m.Store.Apps()
	total := 0
	for _, a := range apps {
		for _, v := range a.Volumes {
			if v.ID != skipVol {
				total += v.SizeMB
			}
		}
	}
	return total
}

// checkVolume validates a volume against the app and the host limits. It returns
// a non-fatal warning when a sparse volume could outgrow the free disk space.
func (m *Manager) checkVolume(app store.App, v store.Volume, growthMB int) (string, error) {
	lim := m.Store.Settings().Storage
	if strings.TrimSpace(v.Name) == "" {
		return "", errors.New("volume name is required")
	}
	if err := validMountPath(v.MountPath); err != nil {
		return "", err
	}
	maxMB := max(1, lim.MaxVolumeGB) * 1024
	if v.SizeMB < minVolumeMB || v.SizeMB > maxMB {
		return "", fmt.Errorf("volume size must be between %d MiB and %d GiB (Settings → Storage)", minVolumeMB, maxMB/1024)
	}
	for _, o := range app.Volumes {
		if o.ID == v.ID {
			continue
		}
		if o.Name == v.Name {
			return "", fmt.Errorf("volume %q already exists", v.Name)
		}
		if path.Clean(o.MountPath) == path.Clean(v.MountPath) {
			return "", fmt.Errorf("%s is already used by volume %q", v.MountPath, o.Name)
		}
	}
	if lim.VolumeQuotaGB > 0 {
		used := m.provisionedMB(v.ID)
		if used+v.SizeMB > lim.VolumeQuotaGB*1024 {
			return "", fmt.Errorf("volume quota exceeded: %d MiB provisioned + %d MiB requested > %d GiB quota", used, v.SizeMB, lim.VolumeQuotaGB)
		}
	}
	free, _ := storage.Free(m.DataDir)
	need := uint64(growthMB) * storage.MiB
	reserve := uint64(max(0, lim.MinFreeGB)) << 30
	if v.Preallocate && need+reserve > free {
		return "", fmt.Errorf("not enough free disk space to preallocate %d MiB (%d MiB free, %d GiB reserved)", growthMB, free/storage.MiB, lim.MinFreeGB)
	}
	if !v.Preallocate && need > free {
		return fmt.Sprintf("the volume is larger than the free disk space (%d MiB); it is sparse, so the host can run out of space before the guest fills it", free/storage.MiB), nil
	}
	return "", nil
}

func newVolumeID() string { return store.NewID()[:8] }

// AddVolume creates the image file right away so errors surface immediately.
// It is attached on the next boot of the VM.
func (m *Manager) AddVolume(appID string, v store.Volume) (store.Volume, string, error) {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	app, err := m.Store.App(appID)
	if err != nil {
		return v, "", err
	}
	if n := m.Store.Settings().Storage.MaxVolumesPerApp; n > 0 && len(app.Volumes) >= n {
		return v, "", fmt.Errorf("an app can have at most %d volumes (Settings → Storage)", n)
	}
	if len(app.Volumes) >= 24 {
		return v, "", errors.New("Firecracker guests support at most 24 extra drives here")
	}
	v.ID, v.CreatedAt = newVolumeID(), time.Now()
	v.Name, v.MountPath = strings.TrimSpace(v.Name), path.Clean(strings.TrimSpace(v.MountPath))
	warn, err := m.checkVolume(app, v, v.SizeMB)
	if err != nil {
		return v, "", err
	}
	if err := storage.CreateVolume(m.VolumePath(appID, v.ID), v.SizeMB, v.Name, v.Preallocate); err != nil {
		return v, "", err
	}
	if _, err := m.Store.UpdateApp(appID, func(a *store.App) { a.Volumes = append(a.Volumes, v) }); err != nil {
		os.Remove(m.VolumePath(appID, v.ID))
		return v, "", err
	}
	return v, warn, nil
}

// UpdateVolume changes mount options and grows the volume. Growth happens now if
// the VM is stopped, otherwise on its next boot.
func (m *Manager) UpdateVolume(appID, volID string, in store.Volume) (store.Volume, string, error) {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	app, err := m.Store.App(appID)
	if err != nil {
		return in, "", err
	}
	idx := -1
	for i, v := range app.Volumes {
		if v.ID == volID {
			idx = i
		}
	}
	if idx < 0 {
		return in, "", store.ErrNotFound
	}
	v := app.Volumes[idx]
	if in.SizeMB < v.SizeMB {
		return v, "", fmt.Errorf("volumes cannot shrink (currently %d MiB); create a new volume and copy the data instead", v.SizeMB)
	}
	growth := in.SizeMB - v.SizeMB
	v.SizeMB = in.SizeMB
	if in.MountPath != "" {
		v.MountPath = path.Clean(strings.TrimSpace(in.MountPath))
	}
	if in.Name != "" {
		v.Name = strings.TrimSpace(in.Name)
	}
	v.ReadOnly = in.ReadOnly
	warn, err := m.checkVolume(app, v, growth)
	if err != nil {
		return v, "", err
	}
	if growth > 0 && m.VMM.PID(appID) == 0 {
		if err := storage.GrowVolume(m.VolumePath(appID, v.ID), v.SizeMB, v.Preallocate); err != nil {
			return v, "", err
		}
	} else if growth > 0 {
		warn = strings.TrimSpace(warn + " The resize is applied on the next restart.")
	}
	_, err = m.Store.UpdateApp(appID, func(a *store.App) {
		for i := range a.Volumes {
			if a.Volumes[i].ID == volID {
				a.Volumes[i] = v
			}
		}
	})
	return v, warn, err
}

// DeleteVolume detaches and destroys a volume. The VM must be stopped, because
// a running guest would keep writing to the unlinked file.
func (m *Manager) DeleteVolume(appID, volID string) error {
	l := m.appLock(appID)
	l.Lock()
	defer l.Unlock()
	if m.VMM.PID(appID) > 0 {
		return errors.New("stop the app before deleting a volume")
	}
	found := false
	_, err := m.Store.UpdateApp(appID, func(a *store.App) {
		out := a.Volumes[:0]
		for _, v := range a.Volumes {
			if v.ID == volID {
				found = true
				continue
			}
			out = append(out, v)
		}
		a.Volumes = out
	})
	if err != nil {
		return err
	}
	if !found {
		return store.ErrNotFound
	}
	return os.Remove(m.VolumePath(appID, volID))
}

// prepareVolumes makes sure every volume file exists at its configured size
// before boot (VM stopped) and returns the drives to attach.
func (m *Manager) prepareVolumes(app store.App) ([]vmm.Drive, error) {
	drives := []vmm.Drive{}
	for _, v := range app.Volumes {
		p := m.VolumePath(app.ID, v.ID)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if err := storage.CreateVolume(p, v.SizeMB, v.Name, v.Preallocate); err != nil {
				return nil, fmt.Errorf("volume %s: %w", v.Name, err)
			}
		} else if cur, err := storage.SizeMB(p); err == nil && cur < v.SizeMB {
			if err := storage.GrowVolume(p, v.SizeMB, v.Preallocate); err != nil {
				return nil, fmt.Errorf("grow volume %s: %w", v.Name, err)
			}
		}
		drives = append(drives, vmm.Drive{ID: "vol_" + v.ID, Path: p, ReadOnly: v.ReadOnly})
	}
	return drives, nil
}

// volumesArg renders FIRESTARTER_VOLUMES for /firestarter-init.
func volumesArg(app store.App) string {
	parts := []string{}
	for i, v := range app.Volumes {
		mode := "rw"
		if v.ReadOnly {
			mode = "ro"
		}
		parts = append(parts, fmt.Sprintf("%s:%s:%s", VolumeDevice(app.Kind, i), v.MountPath, mode))
	}
	return strings.Join(parts, ";")
}

func (m *Manager) removeAppVolumes(appID string) {
	os.RemoveAll(filepath.Join(m.DataDir, "volumes", appID))
}
