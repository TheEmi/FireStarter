package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"firestarter/internal/update"
)

type updateCache struct {
	mu     sync.Mutex
	status *update.Status
	err    string
}

// updateInfo is what Settings → Updates shows.
func (s *Server) updateInfo(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"version": s.Version, "commit": s.Commit}
	cfg, err := update.LoadConfig()
	if err != nil {
		out["config_error"] = err.Error()
	} else {
		out["source_dir"] = cfg.SourceDir
	}
	s.updates.mu.Lock()
	if s.updates.status != nil {
		out["status"] = s.updates.status
	}
	if s.updates.err != "" {
		out["check_error"] = s.updates.err
	}
	s.updates.mu.Unlock()
	out["in_progress"] = update.InProgress(s.DataDir)
	if st, ok := update.ReadState(s.DataDir); ok {
		out["last"] = st
	}
	if f, err := os.Open(update.LogPath(s.DataDir)); err == nil {
		if fi, err := f.Stat(); err == nil && fi.Size() > 64<<10 {
			f.Seek(-64<<10, io.SeekEnd)
		}
		raw, _ := io.ReadAll(f)
		f.Close()
		out["log"] = string(raw)
	}
	writeJSON(w, 200, out)
}

// updateCheck fetches the checkout's upstream and reports what is new.
func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	cfg, err := update.LoadConfig()
	if err != nil {
		writeErr(w, 409, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	st, err := update.Check(ctx, cfg, true)
	s.updates.mu.Lock()
	if err != nil {
		s.updates.status, s.updates.err = nil, err.Error()
	} else {
		s.updates.status, s.updates.err = &st, ""
	}
	s.updates.mu.Unlock()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, st)
}

// updateStart runs the update in the background, outside the service.
func (s *Server) updateStart(w http.ResponseWriter, r *http.Request) {
	if _, err := update.LoadConfig(); err != nil {
		writeErr(w, 409, err)
		return
	}
	if os.Geteuid() != 0 {
		writeErr(w, 409, errors.New("FireStarter is not running as root, so it cannot install an update"))
		return
	}
	if err := update.Start(s.DataDir); err != nil {
		writeErr(w, 409, err)
		return
	}
	writeJSON(w, 202, map[string]bool{"started": true})
}
