package server

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"firestarter/internal/notify"
	"firestarter/internal/store"
)

func validateNotify(n *store.NotifySettings) error {
	t := &n.Telegram
	t.BotToken, t.ChatID = strings.TrimSpace(t.BotToken), strings.TrimSpace(t.ChatID)
	if t.Enabled && (t.BotToken == "" || t.ChatID == "") {
		return errors.New("Telegram needs a bot token and a chat id")
	}
	if strings.ContainsAny(t.BotToken, "/?#@ ") {
		return errors.New("the Telegram bot token looks wrong (it is like 123456:ABC-DEF...)")
	}
	w := &n.Webhook
	w.URL = strings.TrimSpace(w.URL)
	if w.URL != "" {
		u, err := url.Parse(w.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("the notification webhook URL must be an http(s) URL")
		}
	}
	if w.Enabled && w.URL == "" {
		return errors.New("the notification webhook needs a URL")
	}
	return nil
}

// notifyTest sends a test message with the posted (possibly unsaved)
// notification settings: the system ones, or an app's own with {id}.
func (s *Server) notifyTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel string               `json:"channel"`
		Notify  store.NotifySettings `json:"notify"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	var ref *notify.AppRef
	if id := r.PathValue("id"); id != "" {
		a, err := s.Store.App(id)
		if err != nil {
			writeErr(w, errStatus(err), err)
			return
		}
		ref = &notify.AppRef{ID: a.ID, Name: a.Name, Group: a.Group}
	}
	cfg := req.Notify
	// Validate only the channel being tested, as if it were enabled.
	cfg.Telegram.Enabled = req.Channel == "telegram"
	cfg.Webhook.Enabled = req.Channel == "webhook"
	if err := validateNotify(&cfg); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.Notify.Test(s.Store.Settings(), cfg, req.Channel, ref); err != nil {
		writeErr(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) notifyStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Notify.Statuses(""))
}

type appNotifyView struct {
	Notify store.AppNotify          `json:"notify"`
	Status map[string]notify.Status `json:"status"`
	// What the system configuration would do, shown while the app uses it.
	System struct {
		Telegram bool `json:"telegram"`
		Webhook  bool `json:"webhook"`
	} `json:"system"`
}

func (s *Server) appNotifyView(a store.App) appNotifyView {
	v := appNotifyView{Notify: a.Notify, Status: s.Notify.Statuses(notify.Scope(a.ID))}
	if !a.Notify.Custom && a.Notify.Events == (store.NotifyEvents{}) {
		v.Notify.Events = store.DefaultSettings().Notify.Events // a fresh form starts with every event
	}
	sys := s.Store.Settings().Notify
	v.System.Telegram, v.System.Webhook = sys.Telegram.Enabled, sys.Webhook.Enabled
	return v
}

func (s *Server) appNotifyGet(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.App(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	writeJSON(w, 200, s.appNotifyView(a))
}

func (s *Server) appNotifyPut(w http.ResponseWriter, r *http.Request) {
	var in store.AppNotify
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := validateNotify(&in.NotifySettings); err != nil {
		writeErr(w, 400, err)
		return
	}
	a, err := s.Store.UpdateApp(r.PathValue("id"), func(a *store.App) { a.Notify = in })
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	writeJSON(w, 200, s.appNotifyView(a))
}

// GET/PUT /api/notify: the system configuration (the Notifications page).
func (s *Server) getNotify(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"notify": s.Store.Settings().Notify, "status": s.Notify.Statuses("")})
}

func (s *Server) putNotify(w http.ResponseWriter, r *http.Request) {
	var in store.NotifySettings
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := validateNotify(&in); err != nil {
		writeErr(w, 400, err)
		return
	}
	st := s.Store.Settings()
	st.Notify = in
	if err := s.Store.SaveSettings(st); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"notify": in, "status": s.Notify.Statuses("")})
}
