package server

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"firestarter/internal/proxy"
	"firestarter/internal/store"
)

// traefikFetch records the last time Traefik polled its configuration.
type traefikFetch struct {
	mu        sync.Mutex
	Time      time.Time `json:"time"`
	From      string    `json:"from"`
	UserAgent string    `json:"user_agent"`
	Routers   int       `json:"routers"`
	Denied    time.Time `json:"denied"` // last request with a wrong token
}

// domainRe accepts host names (lower case, as stored).
var privateNetRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// middlewareRe allows "name" and "name@provider".
var middlewareRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(@[A-Za-z0-9_-]+)?$`)

// traefikConfig serves Traefik's dynamic configuration (HTTP provider). It is
// authenticated by the Traefik token, not by a dashboard session.
func (s *Server) traefikConfig(w http.ResponseWriter, r *http.Request) {
	ps := s.Store.Settings().Proxy
	tok := r.URL.Query().Get("token")
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok = strings.TrimPrefix(h, "Bearer ")
	}
	if ps.Traefik.Token == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(ps.Traefik.Token)) != 1 {
		s.traefik.mu.Lock()
		s.traefik.Denied = time.Now()
		s.traefik.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, errors.New("wrong or missing token"))
		return
	}
	apps, err := s.Store.Apps()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ps.Enabled || ps.Builtin() {
		// Traefik keeps its last configuration when a fetch fails; an empty
		// one makes it drop FireStarter's routes when the mode is switched off.
		apps = nil
	}
	dashDomain := ""
	if ps.Enabled && !ps.Builtin() {
		dashDomain = ps.DashboardDomain
	}
	cfg := proxy.TraefikConfig(apps, ps.Traefik, dashDomain, s.dashboardURL(ps.Traefik))
	n := 0
	if routers, ok := cfg["http"].(map[string]any)["routers"].(map[string]any); ok {
		n = len(routers)
	}
	s.traefik.mu.Lock()
	s.traefik.Time, s.traefik.From, s.traefik.UserAgent, s.traefik.Routers = time.Now(), r.RemoteAddr, r.UserAgent(), n
	s.traefik.mu.Unlock()
	writeJSON(w, 200, cfg)
}

// dashboardURL is where Traefik sends requests for the dashboard domain.
func (s *Server) dashboardURL(t store.TraefikSettings) string {
	if t.DashboardURL != "" {
		return strings.TrimRight(t.DashboardURL, "/")
	}
	return strings.TrimSuffix(s.providerURL(), "/api/traefik/config")
}

// providerURL is the endpoint a Traefik on the same host should poll.
func (s *Server) providerURL() string {
	host, port, err := net.SplitHostPort(s.Listen)
	if err != nil {
		return "http://127.0.0.1:8080/api/traefik/config"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/api/traefik/config"
}

func (s *Server) traefikStatus(w http.ResponseWriter, r *http.Request) {
	ps := s.Store.Settings().Proxy
	s.traefik.mu.Lock()
	defer s.traefik.mu.Unlock()
	out := map[string]any{
		"provider_url": s.providerURL(),
		"wake_url":     proxy.WakeURL(ps.Traefik),
		"routers":      s.traefik.Routers,
		"from":         s.traefik.From,
		"user_agent":   s.traefik.UserAgent,
	}
	if !s.traefik.Time.IsZero() {
		out["last_fetch"] = s.traefik.Time
	}
	if !s.traefik.Denied.IsZero() {
		out["last_denied"] = s.traefik.Denied
	}
	writeJSON(w, 200, out)
}

// validateProxy normalises the proxy settings.
func validateProxy(p *store.ProxySettings) error {
	switch p.Mode {
	case "":
		p.Mode = store.ProxyBuiltin
	case store.ProxyBuiltin, store.ProxyTraefik:
	default:
		return errors.New("proxy mode must be builtin or traefik")
	}
	t := &p.Traefik
	t.HTTPEntryPoint, t.HTTPSEntryPoint = strings.TrimSpace(t.HTTPEntryPoint), strings.TrimSpace(t.HTTPSEntryPoint)
	t.CertResolver, t.WakeListen, t.WakeURL = strings.TrimSpace(t.CertResolver), strings.TrimSpace(t.WakeListen), strings.TrimSpace(t.WakeURL)
	if p.Mode != store.ProxyTraefik {
		return nil
	}
	if t.Token == "" {
		t.Token = store.RandomSecret(24)
	}
	if len(t.Token) < 16 {
		return errors.New("the Traefik token must be at least 16 characters")
	}
	if !t.TLS && t.HTTPEntryPoint == "" {
		return errors.New("set the HTTP entry point, or enable HTTPS")
	}
	if t.TLS && t.HTTPSEntryPoint == "" {
		return errors.New("set the HTTPS entry point")
	}
	for label, v := range map[string]string{"HTTP entry point": t.HTTPEntryPoint, "HTTPS entry point": t.HTTPSEntryPoint, "certificate resolver": t.CertResolver} {
		if v != "" && !nameRe.MatchString(v) {
			return fmt.Errorf("%s %q: use letters, digits, - and _", label, v)
		}
	}
	if t.WakeListen == "" {
		return errors.New("set the wake endpoint address (needed for scale-to-zero apps)")
	}
	if _, _, err := net.SplitHostPort(t.WakeListen); err != nil {
		return fmt.Errorf("wake endpoint address: %w", err)
	}
	if t.WakeURL != "" {
		u, err := url.Parse(t.WakeURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("wake URL must look like http://host:port")
		}
	}
	return nil
}
