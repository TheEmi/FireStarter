package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"firestarter/internal/deploy"
	"firestarter/internal/store"
)

func validateStorage(st *store.StorageSettings, dm *deploy.Manager) error {
	for name, v := range map[string]int{
		"deployments kept": st.KeepDeployments, "history kept": st.HistoryKeep, "docker cache cap": st.DockerCacheMaxGB,
		"kraft cache cap": st.KraftCacheMaxGB, "minimum free space": st.MinFreeGB, "volume quota": st.VolumeQuotaGB,
	} {
		if v < 0 {
			return fmt.Errorf("%s cannot be negative", name)
		}
	}
	if st.HistoryKeep > 0 && st.HistoryKeep < st.KeepDeployments+1 {
		return errors.New("history kept must be larger than the number of deployments kept for rollback")
	}
	if st.ConsoleLogMaxMB < 1 {
		st.ConsoleLogMaxMB = 1
	}
	if st.CleanupIntervalMin < 5 {
		return errors.New("cleanup interval must be at least 5 minutes")
	}
	if st.MaxVolumeGB < 1 {
		return errors.New("maximum volume size must be at least 1 GiB")
	}
	if st.MaxVolumesPerApp < 1 || st.MaxVolumesPerApp > 24 {
		return errors.New("volumes per app must be between 1 and 24")
	}
	if st.VolumeQuotaGB > 0 {
		if u := dm.Usage(); u != nil && u.VolumesSize > int64(st.VolumeQuotaGB)<<30 {
			return fmt.Errorf("existing volumes already provision %d GiB, above the new quota", u.VolumesSize>>30)
		}
	}
	return nil
}

func (s *Server) storageOverview(w http.ResponseWriter, r *http.Request) {
	u := s.Deploy.Usage()
	if u == nil || r.URL.Query().Get("refresh") == "1" {
		u = s.Deploy.RefreshUsage()
	}
	apps, _ := s.Store.Apps()
	writeJSON(w, 200, map[string]any{
		"usage": u, "last_cleanup": s.Deploy.LastCleanup(), "settings": s.Store.Settings().Storage,
		"names": appNames(apps), "data_dir": s.Deploy.DataDir,
	})
}

func (s *Server) storageCleanup(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Deploy.Cleanup("manual", false))
}

type volumeReq struct {
	Name        string `json:"name"`
	SizeMB      int    `json:"size_mb"`
	MountPath   string `json:"mount_path"`
	ReadOnly    bool   `json:"read_only"`
	Preallocate bool   `json:"preallocate"`
}

func (s *Server) volumeReply(w http.ResponseWriter, appID string, code int, warn string) {
	a, err := s.Store.App(appID)
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	writeJSON(w, code, map[string]any{"app": s.view(a, s.Monitor.LatestVMs()), "warning": strings.TrimSpace(warn)})
}

func restartHint(s *Server, appID string) string {
	if s.Deploy.VMM.PID(appID) > 0 {
		return "Restart the app to attach the change."
	}
	return ""
}

func (s *Server) addVolume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req volumeReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	_, warn, err := s.Deploy.AddVolume(id, store.Volume{Name: req.Name, SizeMB: req.SizeMB, MountPath: req.MountPath,
		ReadOnly: req.ReadOnly, Preallocate: req.Preallocate})
	if err != nil {
		writeErr(w, volumeErrStatus(err), err)
		return
	}
	s.volumeReply(w, id, 201, warn+" "+restartHint(s, id))
}

func (s *Server) updateVolume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req volumeReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	_, warn, err := s.Deploy.UpdateVolume(id, r.PathValue("vid"), store.Volume{Name: req.Name, SizeMB: req.SizeMB,
		MountPath: req.MountPath, ReadOnly: req.ReadOnly})
	if err != nil {
		writeErr(w, volumeErrStatus(err), err)
		return
	}
	if !strings.Contains(warn, "restart") {
		warn += " " + restartHint(s, id)
	}
	s.volumeReply(w, id, 200, warn)
}

func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Deploy.DeleteVolume(id, r.PathValue("vid")); err != nil {
		writeErr(w, volumeErrStatus(err), err)
		return
	}
	s.volumeReply(w, id, 200, "")
}

func volumeErrStatus(err error) int {
	if errors.Is(err, store.ErrNotFound) {
		return 404
	}
	return 400
}
