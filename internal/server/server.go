// Package server exposes the FireStarter HTTP API, the webhook receivers and the
// embedded web UI.
package server

import (
	"bufio"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"firestarter/internal/build"
	"firestarter/internal/deploy"
	"firestarter/internal/gitsrc"
	"firestarter/internal/monitor"
	"firestarter/internal/netmgr"
	"firestarter/internal/notify"
	"firestarter/internal/proxy"
	"firestarter/internal/storage"
	"firestarter/internal/store"
)

type Server struct {
	Store   *store.Store
	Deploy  *deploy.Manager
	Monitor *monitor.Monitor
	Proxy   *proxy.Proxy
	UI      fs.FS
	Listen  string
	Notify  *notify.Notifier
	DataDir string // holds the setup code of a fresh install
	Version string
	Commit  string

	traefik traefikFetch
	logins  limiter
	updates updateCache
	setupMu sync.Mutex
}

const cookieName = "firestarter_session"

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// public
	mux.HandleFunc("GET /api/auth/state", s.authState)
	mux.HandleFunc("POST /api/setup", s.setup)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("POST /webhooks/app/{id}", s.appWebhook)
	mux.HandleFunc("POST /webhooks/source/{id}", s.sourceWebhook)
	mux.HandleFunc("GET /api/traefik/config", s.traefikConfig) // Traefik HTTP provider; token-authenticated

	// authenticated
	a := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.auth(h)) }
	a("GET /api/overview", s.overview)
	a("GET /api/metrics/host", s.hostMetrics)

	a("GET /api/apps", s.listApps)
	a("POST /api/apps", s.createApp)
	a("GET /api/apps/{id}", s.getApp)
	a("PUT /api/apps/{id}", s.updateApp)
	a("DELETE /api/apps/{id}", s.deleteApp)
	a("POST /api/apps/{id}/deploy", s.deployApp)
	a("POST /api/apps/{id}/volumes", s.addVolume)
	a("PUT /api/apps/{id}/volumes/{vid}", s.updateVolume)
	a("DELETE /api/apps/{id}/volumes/{vid}", s.deleteVolume)
	a("POST /api/apps/{id}/{action}", s.appAction)
	a("GET /api/apps/{id}/deployments", s.appDeployments)
	a("GET /api/apps/{id}/metrics", s.appMetrics)
	a("GET /api/apps/{id}/console", s.appConsole)
	a("GET /api/apps/{id}/bootargs", s.appBootArgs)
	a("GET /api/apps/{id}/shell", s.appShell) // WebSocket
	a("GET /api/notify", s.getNotify)
	a("PUT /api/notify", s.putNotify)
	a("POST /api/notify/test", s.notifyTest)
	a("GET /api/notify/status", s.notifyStatus)
	a("GET /api/apps/{id}/env", s.appEnv)
	a("GET /api/apps/{id}/notify", s.appNotifyGet)
	a("PUT /api/apps/{id}/notify", s.appNotifyPut)
	a("POST /api/apps/{id}/notify/test", s.notifyTest)

	a("GET /api/deployments", s.recentDeployments)
	a("GET /api/deployments/{id}/log", s.deploymentLog)
	a("POST /api/deployments/{id}/cancel", s.cancelDeployment)
	a("POST /api/deployments/{id}/redeploy", s.redeploy)

	a("GET /api/sources", s.listSources)
	a("POST /api/sources", s.createSource)
	a("PUT /api/sources/{id}", s.updateSource)
	a("DELETE /api/sources/{id}", s.deleteSource)
	a("POST /api/sources/{id}/test", s.testSource)
	a("GET /api/sources/{id}/repos", s.sourceRepos)
	a("POST /api/github-app/manifest", s.githubManifest)
	a("GET /api/github-app/callback", s.githubCallback)

	a("GET /api/settings", s.getSettings)
	a("PUT /api/settings", s.putSettings)
	a("GET /api/update", s.updateInfo)
	a("POST /api/update/check", s.updateCheck)
	a("POST /api/update", s.updateStart)
	a("GET /api/network/rules", s.networkRules)
	a("GET /api/traefik/status", s.traefikStatus)
	a("GET /api/storage", s.storageOverview)
	a("POST /api/storage/cleanup", s.storageCleanup)
	a("POST /api/password", s.changePassword)

	mux.Handle("GET /", s.static())
	if s.logins.now == nil {
		s.logins.now = time.Now
	}
	return logRequests(s.securityHeaders(mux))
}

// ---------------- helpers ----------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func errStatus(err error) int {
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	return dec.Decode(v)
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack lets WebSocket handlers (the shell) take over the connection.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("connection cannot be hijacked")
	}
	s.code = http.StatusSwitchingProtocols
	return h.Hijack()
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		h.ServeHTTP(rec, r)
		if !strings.HasPrefix(r.URL.Path, "/api/") || rec.code >= 400 || r.Method != http.MethodGet {
			if !strings.HasPrefix(r.URL.Path, "/assets") {
				log.Printf("%s %s %d", r.Method, r.URL.Path, rec.code)
			}
		}
	})
}

func (s *Server) static() http.Handler {
	files := http.FileServerFS(s.UI)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if _, err := fs.Stat(s.UI, strings.TrimPrefix(r.URL.Path, "/")); err != nil || r.URL.Path == "/" {
			r.URL.Path = "/" // SPA fallback
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

// ---------------- auth ----------------

func (s *Server) passwordHash() string {
	var h string
	s.Store.GetKV("password", &h)
	return h
}

func (s *Server) authed(r *http.Request) bool {
	if c, err := r.Cookie(cookieName); err == nil && s.Store.ValidSession(c.Value) {
		return true
	}
	if tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); tok != "" {
		want := s.Store.Settings().APIToken
		return want != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(want)) == 1
	}
	return false
}

func (s *Server) auth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			writeErr(w, http.StatusUnauthorized, errors.New("authentication required"))
			return
		}
		// CSRF: state-changing requests from browsers must be same-origin.
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" && !strings.HasSuffix(o, "://"+r.Host) {
				writeErr(w, http.StatusForbidden, errors.New("cross-origin request rejected"))
				return
			}
		}
		h(w, r)
	})
}

func (s *Server) authState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]bool{"setup_needed": s.passwordHash() == "", "authed": s.authed(r), "https": s.isHTTPS(r)})
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request) {
	tok, err := s.Store.CreateSession(14 * 24 * time.Hour)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: s.isHTTPS(r), MaxAge: 14 * 24 * 3600})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	s.setupMu.Lock() // two racing setups must not both win
	defer s.setupMu.Unlock()
	if s.passwordHash() != "" {
		writeErr(w, http.StatusConflict, errors.New("already set up"))
		return
	}
	var req struct {
		Code      string `json:"code"`
		Password  string `json:"password"`
		PublicURL string `json:"public_url"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !s.throttled(w, r, func() bool { return s.setupCodeOK(req.Code) }) {
		if w.Header().Get("Retry-After") == "" {
			writeErr(w, http.StatusForbidden, errSetupCode)
		}
		return
	}
	if len(req.Password) < 8 {
		writeErr(w, 400, errors.New("password must be at least 8 characters"))
		return
	}
	h, _ := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err := s.Store.PutKV("password", string(h)); err != nil {
		writeErr(w, 500, err)
		return
	}
	os.Remove(SetupCodePath(s.DataDir))
	if req.PublicURL != "" {
		st := s.Store.Settings()
		st.PublicURL = strings.TrimRight(req.PublicURL, "/")
		s.Store.SaveSettings(st)
	}
	s.startSession(w, r)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	readJSON(r, &req)
	h := s.passwordHash()
	if !s.throttled(w, r, func() bool {
		return h != "" && bcrypt.CompareHashAndPassword([]byte(h), []byte(req.Password)) == nil
	}) {
		if w.Header().Get("Retry-After") == "" {
			writeErr(w, http.StatusUnauthorized, errors.New("wrong password"))
		}
		return
	}
	s.startSession(w, r)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.Store.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.isHTTPS(r)})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	readJSON(r, &req)
	if !s.throttled(w, r, func() bool {
		return bcrypt.CompareHashAndPassword([]byte(s.passwordHash()), []byte(req.Current)) == nil
	}) {
		if w.Header().Get("Retry-After") == "" {
			writeErr(w, 403, errors.New("current password is wrong"))
		}
		return
	}
	if len(req.New) < 8 {
		writeErr(w, 400, errors.New("password must be at least 8 characters"))
		return
	}
	h, _ := bcrypt.GenerateFromPassword([]byte(req.New), bcrypt.DefaultCost)
	if err := s.Store.PutKV("password", string(h)); err != nil {
		writeErr(w, 500, err)
		return
	}
	// A changed password ends every session (a stolen cookie included); this
	// browser gets a new one.
	if err := s.Store.DeleteSessions(); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.startSession(w, r)
}

// ---------------- views ----------------

type volumeView struct {
	store.Volume
	Device     string `json:"device"`
	Allocated  int64  `json:"allocated"`    // bytes used on the host
	FileSizeMB int    `json:"file_size_mb"` // current image size; < size_mb means a pending resize
}

type appView struct {
	store.App
	VolumeInfo []volumeView      `json:"volume_info"`
	Disk       *deploy.AppUsage  `json:"disk,omitempty"`
	Status     deploy.Status     `json:"status"`
	Building   bool              `json:"building"`
	Metrics    *monitor.VMSample `json:"metrics,omitempty"`
	WebhookURL string            `json:"webhook_url"`
	HasKey     bool              `json:"has_deploy_key"`
	Deployment *store.Deployment `json:"deployment,omitempty"`
}

func (s *Server) view(a store.App, latest map[string]monitor.VMSample) appView {
	v := appView{App: a, Status: s.Deploy.Status(a), Building: s.Deploy.Building(a.ID), HasKey: a.DeployKeyPriv != ""}
	v.DeployKeyPriv = ""
	v.Notify = store.AppNotify{Custom: a.Notify.Custom} // tokens only through /notify
	// Variable names only; values never leave the server. Plain env of apps
	// saved before env and secrets merged is listed the same way.
	if n := len(a.Runtime.Secrets) + len(a.Runtime.Env); n > 0 {
		masked := make(map[string]string, n)
		for k := range a.Runtime.Env {
			masked[k] = ""
		}
		for k := range a.Runtime.Secrets {
			masked[k] = ""
		}
		v.Runtime.Secrets, v.Runtime.Env = masked, nil
	}
	v.WebhookURL = strings.TrimRight(s.Store.Settings().PublicURL, "/") + "/webhooks/app/" + a.ID
	v.Disk = s.Deploy.AppUsage(a.ID)
	v.VolumeInfo = []volumeView{}
	for i, vol := range a.Volumes {
		p := s.Deploy.VolumePath(a.ID, vol.ID)
		size, _ := storage.SizeMB(p)
		v.VolumeInfo = append(v.VolumeInfo, volumeView{Volume: vol, Device: deploy.VolumeDevice(a.Kind, i),
			Allocated: storage.Allocated(p), FileSizeMB: size})
	}
	if m, ok := latest[a.ID]; ok && v.Status.PID > 0 {
		v.Metrics = &m
	}
	if a.ActiveDeployment != "" {
		if d, err := s.Store.Deployment(a.ActiveDeployment); err == nil {
			v.Deployment = &d
		}
	}
	return v
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	apps, _ := s.Store.Apps()
	latest := s.Monitor.LatestVMs()
	views := make([]appView, 0, len(apps))
	for _, a := range apps {
		views = append(views, s.view(a, latest))
	}
	deps, _ := s.Store.Deployments("", 10)
	host := s.Monitor.Host(time.Now().Add(-15 * time.Minute).UnixMilli())
	writeJSON(w, 200, map[string]any{
		"info": monitor.Info(), "host": host, "apps": views, "deployments": deps,
		"names": appNames(apps),
	})
}

func appNames(apps []store.App) map[string]string {
	out := map[string]string{}
	for _, a := range apps {
		out[a.ID] = a.Name
	}
	return out
}

func sinceParam(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	return n
}

func (s *Server) hostMetrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Monitor.Host(sinceParam(r)))
}

func (s *Server) appMetrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Monitor.VM(r.PathValue("id"), sinceParam(r)))
}

// ---------------- apps ----------------

func (s *Server) listApps(w http.ResponseWriter, r *http.Request) {
	apps, err := s.Store.Apps()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	latest := s.Monitor.LatestVMs()
	out := make([]appView, 0, len(apps))
	for _, a := range apps {
		out = append(out, s.view(a, latest))
	}
	writeJSON(w, 200, out)
}

func (s *Server) getApp(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.App(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	writeJSON(w, 200, s.view(a, s.Monitor.LatestVMs()))
}

// validate normalises user-editable fields and checks for conflicts with other apps.
func (s *Server) validate(a *store.App, settings store.Settings) error {
	a.Name = strings.TrimSpace(a.Name)
	a.RepoURL = strings.TrimSpace(a.RepoURL)
	a.Group = strings.Join(strings.Fields(a.Group), " ")
	if a.Name == "" {
		return errors.New("name is required")
	}
	if utf8.RuneCountInString(a.Group) > 48 {
		return errors.New("group name is longer than 48 characters")
	}
	if strings.IndexFunc(a.Group, unicode.IsControl) >= 0 {
		return errors.New("group name contains control characters")
	}
	if a.Kind != store.KindUnikernel && a.Kind != store.KindMicroVM {
		return errors.New("kind must be unikernel or microvm")
	}
	a.Image = strings.TrimSpace(a.Image)
	if a.Image != "" {
		if a.Kind != store.KindMicroVM {
			return errors.New("container images run as Linux microVMs")
		}
		if len(a.Image) > 255 || !build.ImageRefRe.MatchString(a.Image) {
			return fmt.Errorf("%q is not a valid image reference (e.g. nginx:1.27 or ghcr.io/owner/app:tag)", a.Image)
		}
		a.AutoDeploy = false // nothing pushes to an image source
	} else if a.RepoURL == "" {
		return errors.New("repository URL is required")
	}
	// Plain env (older clients, the API) joins the encrypted variables; a
	// name sent in both keeps the secrets value.
	for k, v := range a.Runtime.Env {
		if _, dup := a.Runtime.Secrets[k]; !dup {
			if a.Runtime.Secrets == nil {
				a.Runtime.Secrets = map[string]string{}
			}
			a.Runtime.Secrets[k] = v
		}
	}
	a.Runtime.Env = nil
	for k := range a.Runtime.Secrets {
		if !deploy.EnvNameRe.MatchString(strings.TrimSpace(k)) {
			return fmt.Errorf("environment variable name %q: use letters, digits and _ (not starting with a digit)", k)
		}
	}
	a.Net.PrivateNetwork = strings.ToLower(strings.TrimSpace(a.Net.PrivateNetwork))
	if a.Net.PrivateNetwork != "" && !privateNetRe.MatchString(a.Net.PrivateNetwork) {
		return errors.New("private network name: 1-32 lowercase letters, digits and dashes")
	}
	if a.Branch == "" {
		a.Branch = "main"
	}
	if a.SourceID != "" {
		if _, err := s.Store.Source(a.SourceID); err != nil {
			return errors.New("unknown git source")
		}
	}
	if a.Runtime.VCPUs <= 0 {
		a.Runtime.VCPUs = 1
	}
	if a.Runtime.VCPUs > 32 {
		return errors.New("at most 32 vCPUs")
	}
	if a.Runtime.MemoryMB <= 0 {
		a.Runtime.MemoryMB = map[store.AppKind]int{store.KindUnikernel: 64, store.KindMicroVM: 256}[a.Kind]
	}
	if a.Runtime.StopTimeoutSec < 0 || a.Runtime.StopTimeoutSec > 900 {
		return errors.New("stop timeout must be at most 900 seconds")
	}
	sc := &a.Runtime.Scale
	if sc.IdleMin < 0 || sc.IdleMin > 7*24*60 {
		return errors.New("idle time must be between 1 minute and 7 days")
	}
	if sc.WakeTimeoutSec < 0 || sc.WakeTimeoutSec > 600 {
		return errors.New("wake timeout must be at most 600 seconds")
	}
	switch sc.Mode {
	case "", "suspend", "stop":
	default:
		return errors.New("scale-to-zero mode must be suspend or stop")
	}
	if sc.ToZero {
		if sc.Mode == "" {
			sc.Mode = "suspend"
		}
		if sc.IdleMin == 0 {
			sc.IdleMin = store.DefaultIdleMin
		}
		if sc.WakeTimeoutSec == 0 {
			sc.WakeTimeoutSec = store.DefaultWakeTimeoutSec
		}
		wakeable := len(a.Net.Domains) > 0
		for _, p := range a.Net.Ports {
			wakeable = wakeable || p.Proto != "udp"
		}
		if !wakeable {
			return errors.New("scale to zero needs a domain or a TCP port forward: nothing else can wake the app")
		}
	}
	switch a.Runtime.Restart {
	case "", "on-failure", "always", "never":
	default:
		return errors.New("restart must be always, on-failure or never")
	}
	switch a.Build.RootfsType {
	case "", "cpio", "erofs":
	default:
		return errors.New("rootfs type must be cpio or erofs")
	}
	_, prefix, err := netmgr.Gateway(settings.Network.Subnet)
	if err != nil {
		return err
	}
	if a.Net.IP != "" {
		ip, err := netip.ParseAddr(a.Net.IP)
		gw, _, _ := netmgr.Gateway(settings.Network.Subnet)
		if err != nil || !prefix.Contains(ip) || ip == gw || ip == prefix.Addr() {
			return fmt.Errorf("IP %s is not a usable address in %s", a.Net.IP, prefix)
		}
	}
	if a.Net.ProxyPort < 0 || a.Net.ProxyPort > 65535 {
		return errors.New("invalid proxy port")
	}
	domains := []string{}
	for _, d := range a.Net.Domains {
		d = strings.ToLower(strings.TrimSpace(d))
		d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
		d = strings.TrimRight(d, "/")
		if d == "" {
			continue
		}
		if !domainRe.MatchString(d) {
			return fmt.Errorf("%q is not a valid host name", d)
		}
		if d == settings.Proxy.DashboardDomain {
			return fmt.Errorf("%s is the dashboard's domain", d)
		}
		domains = append(domains, d)
	}
	a.Net.Domains = domains
	mws := []string{}
	for _, mw := range a.Net.Middlewares {
		mw = strings.TrimSpace(mw)
		if mw == "" {
			continue
		}
		if !middlewareRe.MatchString(mw) {
			return fmt.Errorf("middleware %q: use a name like auth or auth@file", mw)
		}
		mws = append(mws, mw)
	}
	a.Net.Middlewares = mws
	if len(domains) > 0 && a.Net.ProxyPort == 0 {
		return errors.New("set the guest port the proxy forwards domains to")
	}
	if a.Runtime.ZeroDowntime {
		if len(a.Volumes) > 0 {
			return errors.New("zero-downtime deploys need an app without volumes: two VMs cannot share a disk")
		}
		hasPort := a.Net.ProxyPort > 0
		for _, p := range a.Net.Ports {
			hasPort = hasPort || (p.Proto != "udp" && p.GuestPort > 0)
		}
		if !hasPort {
			return errors.New("zero-downtime deploys need a proxy port or a TCP port forward, to know when the new VM answers")
		}
	} else {
		a.Net.AltIP = "" // only zero-downtime apps keep a second address
	}
	seen := map[string]bool{}
	for i, p := range a.Net.Ports {
		if p.Proto == "" {
			a.Net.Ports[i].Proto = "tcp"
		}
		if p.HostPort < 1 || p.HostPort > 65535 || p.GuestPort < 1 || p.GuestPort > 65535 {
			return fmt.Errorf("invalid port mapping %d -> %d", p.HostPort, p.GuestPort)
		}
		key := fmt.Sprintf("%s/%d", a.Net.Ports[i].Proto, p.HostPort)
		if seen[key] {
			return fmt.Errorf("host port %s is mapped twice", key)
		}
		seen[key] = true
	}
	others, _ := s.Store.Apps()
	for _, o := range others {
		if o.ID == a.ID {
			continue
		}
		for _, mine := range []string{a.Net.IP, a.Net.AltIP} {
			if mine != "" && (o.Net.IP == mine || o.Net.AltIP == mine) {
				return fmt.Errorf("IP %s is used by %s", mine, o.Name)
			}
		}
		for _, p := range o.Net.Ports {
			if seen[fmt.Sprintf("%s/%d", p.Proto, p.HostPort)] {
				return fmt.Errorf("host port %d/%s is used by %s", p.HostPort, p.Proto, o.Name)
			}
		}
		for _, d := range o.Net.Domains {
			for _, mine := range a.Net.Domains {
				if d == mine {
					return fmt.Errorf("domain %s is used by %s", d, o.Name)
				}
			}
		}
	}
	return nil
}

func (s *Server) usedIPs(except string) []string {
	apps, _ := s.Store.Apps()
	out := []string{}
	for _, a := range apps {
		if a.ID != except {
			for _, ip := range []string{a.Net.IP, a.Net.AltIP} {
				if ip != "" {
					out = append(out, ip)
				}
			}
		}
	}
	return out
}

// allocAltIP gives a zero-downtime app its second address.
func (s *Server) allocAltIP(a *store.App, settings store.Settings) error {
	if !a.Runtime.ZeroDowntime || a.Net.AltIP != "" {
		return nil
	}
	ip, err := netmgr.AllocateIP(settings.Network.Subnet, append(s.usedIPs(a.ID), a.Net.IP))
	if err != nil {
		return fmt.Errorf("zero-downtime deploys need a second address: %w", err)
	}
	a.Net.AltIP = ip
	return nil
}

// mergeSecrets applies submitted variables to the stored ones: a non-empty
// value replaces (sealed), an empty value keeps the stored value (or is a new
// empty variable), and names that are not submitted are deleted. curPlain is
// the plain env of apps saved before env and secrets merged; it gets sealed.
func (s *Server) mergeSecrets(in, cur, curPlain map[string]string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		k = strings.TrimSpace(k)
		if v == "" {
			if old, ok := cur[k]; ok {
				out[k] = old
				continue
			}
			v = curPlain[k]
		}
		sealed, err := s.Store.Seal(v)
		if err != nil {
			return nil, fmt.Errorf("encrypt secret %s: %w", k, err)
		}
		out[k] = sealed
	}
	return out, nil
}

// appEnv returns an app's environment variables with their values
// decrypted, for the configuration editor and `firestarter env`. App views
// elsewhere only carry the names.
func (s *Server) appEnv(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.App(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	env, err := s.Store.AppEnv(a)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if env == nil {
		env = map[string]string{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"env": env})
}

func (s *Server) createApp(w http.ResponseWriter, r *http.Request) {
	var a store.App
	if err := readJSON(r, &a); err != nil {
		writeErr(w, 400, err)
		return
	}
	settings := s.Store.Settings()
	a.ID = store.NewID()
	a.CreatedAt = time.Now()
	a.Desired = "stopped"
	a.ActiveDeployment, a.PID = "", 0
	a.Volumes = nil // added through /volumes after creation
	if a.Runtime.Restart == "" {
		a.Runtime.Restart = "on-failure"
	}
	if a.Net.IP == "" {
		ip, err := netmgr.AllocateIP(settings.Network.Subnet, s.usedIPs(""))
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		a.Net.IP = ip
	}
	a.Net.AltIP, a.Net.Slot = "", 0
	if err := s.validate(&a, settings); err != nil {
		writeErr(w, 400, err)
		return
	}
	secrets, err := s.mergeSecrets(a.Runtime.Secrets, nil, nil)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	a.Runtime.Secrets = secrets
	if err := s.allocAltIP(&a, settings); err != nil {
		writeErr(w, 400, err)
		return
	}
	a.Net.MAC = netmgr.MACFor(a.Net.IP)
	a.WebhookSecret = store.RandomSecret(20)
	pub, priv, err := gitsrc.GenerateDeployKey("firestarter-" + a.ID)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	a.DeployKeyPub, a.DeployKeyPriv = pub, priv
	if err := s.Store.PutApp(a); err != nil {
		writeErr(w, 500, err)
		return
	}
	if err := s.Deploy.ApplyRules(); err != nil {
		log.Printf("apply rules: %v", err)
	}
	writeJSON(w, 201, s.view(a, nil))
}

func (s *Server) updateApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in store.App
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	settings := s.Store.Settings()
	cur, err := s.Store.App(id)
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	// Server-managed fields are never taken from the request.
	in.ID, in.CreatedAt = cur.ID, cur.CreatedAt
	in.WebhookSecret, in.DeployKeyPub, in.DeployKeyPriv = cur.WebhookSecret, cur.DeployKeyPub, cur.DeployKeyPriv
	in.Desired, in.ActiveDeployment, in.PID, in.Sleeping = cur.Desired, cur.ActiveDeployment, cur.PID, cur.Sleeping
	in.Volumes = cur.Volumes // managed through /volumes endpoints
	in.Net.AltIP, in.Net.Slot = cur.Net.AltIP, cur.Net.Slot
	in.Notify = cur.Notify // managed through /notify
	if in.Net.IP == "" {
		in.Net.IP = cur.Net.IP
	}
	if err := s.validate(&in, settings); err != nil {
		writeErr(w, 400, err)
		return
	}
	var secrets map[string]string
	if r.URL.Query().Get("env") == "exact" {
		// The client sent every value (it read them from /env): store them
		// as they are, so a variable cleared to "" stays empty.
		secrets, err = s.mergeSecrets(in.Runtime.Secrets, nil, nil)
	} else {
		secrets, err = s.mergeSecrets(in.Runtime.Secrets, cur.Runtime.Secrets, cur.Runtime.Env)
	}
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	in.Runtime.Secrets = secrets
	if err := s.allocAltIP(&in, settings); err != nil {
		writeErr(w, 400, err)
		return
	}
	in.Net.MAC = netmgr.MACFor(in.Net.IP)
	saved, err := s.Store.UpdateApp(id, func(a *store.App) {
		pid, desired, active, vols, sleeping, slot := a.PID, a.Desired, a.ActiveDeployment, a.Volumes, a.Sleeping, a.Net.Slot
		*a = in
		a.PID, a.Desired, a.ActiveDeployment, a.Volumes, a.Sleeping, a.Net.Slot = pid, desired, active, vols, sleeping, slot
	})
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if err := s.Deploy.ApplyRules(); err != nil {
		writeErr(w, 500, fmt.Errorf("saved, but applying firewall rules failed: %w", err))
		return
	}
	writeJSON(w, 200, s.view(saved, s.Monitor.LatestVMs()))
}

func (s *Server) deleteApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Deploy.Delete(id); err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	s.Monitor.Forget(id)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) deployApp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Commit string `json:"commit"`
	}
	readJSON(r, &req)
	d, err := s.Deploy.Deploy(r.PathValue("id"), "manual", strings.TrimSpace(req.Commit), "")
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	writeJSON(w, 201, d)
}

func (s *Server) appAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.App(id); err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	var err error
	switch r.PathValue("action") {
	case "start":
		err = s.Deploy.Start(id)
	case "stop":
		err = s.Deploy.Stop(id)
	case "restart":
		err = s.Deploy.Restart(id)
	case "sleep":
		err = s.Deploy.Sleep(id, true)
	case "wake":
		a, _ := s.Store.App(id)
		err = s.Deploy.Wake(r.Context(), id, a.Net.ProxyPort)
	case "pause":
		err = s.Deploy.VMM.Pause(id)
	case "resume":
		err = s.Deploy.VMM.Resume(id)
	case "deploy-key":
		pub, priv, kerr := gitsrc.GenerateDeployKey("firestarter-" + id)
		if kerr != nil {
			err = kerr
			break
		}
		_, err = s.Store.UpdateApp(id, func(a *store.App) { a.DeployKeyPub, a.DeployKeyPriv = pub, priv })
	case "webhook-secret":
		_, err = s.Store.UpdateApp(id, func(a *store.App) { a.WebhookSecret = store.RandomSecret(20) })
	default:
		writeErr(w, 404, errors.New("unknown action"))
		return
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	a, _ := s.Store.App(id)
	writeJSON(w, 200, s.view(a, s.Monitor.LatestVMs()))
}

func (s *Server) appDeployments(w http.ResponseWriter, r *http.Request) {
	deps, err := s.Store.Deployments(r.PathValue("id"), 50)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, deps)
}

func (s *Server) recentDeployments(w http.ResponseWriter, r *http.Request) {
	deps, err := s.Store.Deployments("", 50)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	apps, _ := s.Store.Apps()
	writeJSON(w, 200, map[string]any{"deployments": deps, "names": appNames(apps)})
}

// tail serves a log file from an offset so the UI can poll incrementally.
func tail(w http.ResponseWriter, r *http.Request, path string) {
	off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	f, err := os.Open(path)
	if err != nil {
		writeJSON(w, 200, map[string]any{"data": "", "offset": 0})
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	size := fi.Size()
	if off < 0 || off > size {
		off = 0
	}
	const maxChunk = 512 << 10
	if off == 0 && size > maxChunk {
		off = size - maxChunk
	}
	f.Seek(off, io.SeekStart)
	buf, _ := io.ReadAll(io.LimitReader(f, maxChunk))
	writeJSON(w, 200, map[string]any{"data": string(buf), "offset": off + int64(len(buf))})
}

func (s *Server) appConsole(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.App(r.PathValue("id")) // never build a path from an unchecked id
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	tail(w, r, s.Deploy.ConsoleLog(a.ID))
}

func (s *Server) appBootArgs(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.App(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	var d store.Deployment
	if a.ActiveDeployment != "" {
		d, _ = s.Store.Deployment(a.ActiveDeployment)
	}
	args, err := deploy.BootArgs(deploy.MaskSecrets(a), d, s.Store.Settings().Network)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]string{"boot_args": args})
}

func (s *Server) deploymentLog(w http.ResponseWriter, r *http.Request) {
	d, err := s.Store.Deployment(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	tail(w, r, s.Deploy.BuildLog(d.AppID, d.ID))
}

func (s *Server) cancelDeployment(w http.ResponseWriter, r *http.Request) {
	if !s.Deploy.Cancel(r.PathValue("id")) {
		writeErr(w, 409, errors.New("deployment is not in progress"))
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) redeploy(w http.ResponseWriter, r *http.Request) {
	d, err := s.Store.Deployment(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	if err := s.Deploy.Redeploy(d.AppID, d.ID); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// ---------------- settings ----------------

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Store.Settings())
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	old := s.Store.Settings()
	in := old
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	in.PublicURL = strings.TrimRight(strings.TrimSpace(in.PublicURL), "/")
	if _, _, err := netmgr.Gateway(in.Network.Subnet); err != nil {
		writeErr(w, 400, err)
		return
	}
	if in.Network.Bridge == "" || len(in.Network.Bridge) > 15 {
		writeErr(w, 400, errors.New("bridge name must be 1-15 characters"))
		return
	}
	if in.Network.Subnet != old.Network.Subnet || in.Network.Bridge != old.Network.Bridge {
		if len(s.Deploy.VMM.Running()) > 0 {
			writeErr(w, 409, errors.New("stop all VMs before changing the bridge or subnet"))
			return
		}
	}
	if in.Build.MaxConcurrent <= 0 {
		in.Build.MaxConcurrent = 1
	}
	if err := validateStorage(&in.Storage, s.Deploy); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := validateProxy(&in.Proxy); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := validateNotify(&in.Notify); err != nil {
		writeErr(w, 400, err)
		return
	}
	allApps, _ := s.Store.Apps()
	if err := validateSecurity(&in, allApps); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.Store.SaveSettings(in); err != nil {
		writeErr(w, 500, err)
		return
	}
	warnings := []string{}
	if in.Network.Subnet != old.Network.Subnet {
		// Re-address every app into the new subnet.
		apps, _ := s.Store.Apps()
		used := []string{}
		for _, a := range apps {
			ip, err := netmgr.AllocateIP(in.Network.Subnet, used)
			if err != nil {
				warnings = append(warnings, err.Error())
				break
			}
			used = append(used, ip)
			alt := ""
			if a.Runtime.ZeroDowntime {
				if alt, err = netmgr.AllocateIP(in.Network.Subnet, used); err == nil {
					used = append(used, alt)
				} else {
					alt = "" // allocated again when the app is saved
				}
			}
			s.Store.UpdateApp(a.ID, func(a *store.App) {
				a.Net.IP, a.Net.MAC, a.Net.AltIP, a.Net.Slot = ip, netmgr.MACFor(ip), alt, 0
			})
		}
	}
	if in.Network.Bridge != old.Network.Bridge {
		warnings = append(warnings, "old bridge "+old.Network.Bridge+" was left in place; delete it with `ip link del "+old.Network.Bridge+"`")
	}
	if err := s.Deploy.Net.EnsureBridge(in.Network); err != nil {
		warnings = append(warnings, err.Error())
	}
	if err := s.Deploy.ApplyRules(); err != nil {
		warnings = append(warnings, err.Error())
	}
	if err := s.Proxy.Apply(in.Proxy); err != nil {
		warnings = append(warnings, err.Error())
	}
	if in.Build.MaxConcurrent != old.Build.MaxConcurrent {
		warnings = append(warnings, "build concurrency takes effect after restarting firestarter")
	}
	writeJSON(w, 200, map[string]any{"settings": in, "warnings": warnings})
}

func (s *Server) networkRules(w http.ResponseWriter, r *http.Request) {
	apps, _ := s.Store.Apps()
	st := s.Store.Settings()
	rules, err := netmgr.Rules(netmgr.WithProxyPorts(st.Network, st.Proxy), apps)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]string{"rules": rules})
}
