package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"firestarter/internal/store"
)

func traefikSettings() store.TraefikSettings {
	return store.DefaultSettings().Proxy.Traefik
}

func apps() []store.App {
	return []store.App{
		{ID: "a1", Name: "Web Site", Net: store.NetConfig{IP: "10.88.0.2", ProxyPort: 8080,
			Domains: []string{"example.com", "www.example.com"}, Middlewares: []string{"auth@file"}}},
		{ID: "b2", Name: "lazy", Runtime: store.RuntimeConfig{Scale: store.ScaleConfig{ToZero: true}},
			Net: store.NetConfig{IP: "10.88.0.3", ProxyPort: 3000, Domains: []string{"lazy.example.com"}}},
		{ID: "c3", Name: "no-domain", Net: store.NetConfig{IP: "10.88.0.4", ProxyPort: 80}},
	}
}

// roundTrip turns the config into the generic JSON Traefik receives.
func roundTrip(t *testing.T, v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	json.Unmarshal(raw, &out)
	return out
}

func get(m any, path ...string) any {
	for _, k := range path {
		mm, ok := m.(map[string]any)
		if !ok {
			return nil
		}
		m = mm[k]
	}
	return m
}

func TestTraefikConfigTLS(t *testing.T) {
	cfg := roundTrip(t, TraefikConfig(apps(), traefikSettings(), "", ""))
	web := get(cfg, "http", "routers", "fs-web-site-a1")
	if web == nil {
		t.Fatalf("router missing: %v", cfg)
	}
	if r := get(web, "rule"); r != "Host(`example.com`) || Host(`www.example.com`)" {
		t.Fatalf("rule %v", r)
	}
	if ep := get(web, "entryPoints").([]any); len(ep) != 1 || ep[0] != "websecure" {
		t.Fatalf("entry points %v", ep)
	}
	if cr := get(web, "tls", "certResolver"); cr != "letsencrypt" {
		t.Fatalf("cert resolver %v", cr)
	}
	if mw := get(web, "middlewares").([]any); mw[0] != "auth@file" {
		t.Fatalf("middlewares %v", mw)
	}
	redirect := get(cfg, "http", "routers", "fs-web-site-a1-http")
	if mw := get(redirect, "middlewares").([]any); mw[0] != RedirectMiddleware {
		t.Fatalf("http router should redirect: %v", redirect)
	}
	if get(cfg, "http", "middlewares", RedirectMiddleware, "redirectScheme", "scheme") != "https" {
		t.Fatal("redirect middleware not defined")
	}
	// Always-on apps go straight to the guest, scale-to-zero apps through the wake endpoint.
	if u := get(cfg, "http", "services", "fs-web-site-a1", "loadBalancer", "servers").([]any)[0]; get(u, "url") != "http://10.88.0.2:8080" {
		t.Fatalf("direct url %v", u)
	}
	if u := get(cfg, "http", "services", "fs-lazy-b2", "loadBalancer", "servers").([]any)[0]; get(u, "url") != "http://127.0.0.1:8099" {
		t.Fatalf("wake url %v", u)
	}
	if get(cfg, "http", "routers", "fs-no-domain-c3") != nil {
		t.Fatal("app without domains got a router")
	}
}

func TestTraefikConfigPlainHTTP(t *testing.T) {
	ts := traefikSettings()
	ts.TLS, ts.WakeURL = false, "http://172.17.0.1:8099/"
	cfg := roundTrip(t, TraefikConfig(apps(), ts, "", ""))
	web := get(cfg, "http", "routers", "fs-web-site-a1")
	if get(web, "tls") != nil || get(web, "entryPoints").([]any)[0] != "web" {
		t.Fatalf("plain http router %v", web)
	}
	if get(cfg, "http", "routers", "fs-web-site-a1-http") != nil {
		t.Fatal("no redirect expected without TLS")
	}
	if u := get(cfg, "http", "services", "fs-lazy-b2", "loadBalancer", "servers").([]any)[0]; get(u, "url") != "http://172.17.0.1:8099" {
		t.Fatalf("wake url override %v", u)
	}
	// Without apps the config must still be non-empty, or Traefik keeps stale routes.
	empty := roundTrip(t, TraefikConfig(nil, ts, "", ""))
	if get(empty, "http", "routers") != nil || get(empty, "http", "middlewares", RedirectMiddleware) == nil {
		t.Fatalf("empty config %v", empty)
	}
}

type fakeWaker struct{ woke []string }

func (f *fakeWaker) Hold(string) func() { return func() {} }
func (f *fakeWaker) Wake(_ context.Context, id string, _ int) error {
	f.woke = append(f.woke, id)
	return nil
}

// The wake endpoint keeps Traefik's forwarded headers and wakes the app.
func TestWakeEndpointHeaders(t *testing.T) {
	seen := make(chan http.Header, 1)
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		io.WriteString(w, "ok "+r.Host)
	}))
	defer guest.Close()
	addr := guest.Listener.Addr().(*net.TCPAddr)
	p := New(t.TempDir(), func() map[string]Route {
		return map[string]Route{"lazy.example.com": {Target: addr.String(), AppID: "b2", Port: addr.Port}}
	})
	w := &fakeWaker{}
	p.Waker = w
	ps := store.ProxySettings{Enabled: true, Mode: store.ProxyTraefik, Traefik: traefikSettings()}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ps.Traefik.WakeListen = ln.Addr().String()
	ln.Close()
	if err := p.Apply(ps); err != nil {
		t.Fatal(err)
	}
	defer p.Apply(store.ProxySettings{})

	req, _ := http.NewRequest("GET", "http://"+ps.Traefik.WakeListen+"/", nil)
	req.Host = "lazy.example.com"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "lazy.example.com")
	var resp *http.Response
	var err error
	for i := 0; i < 50; i++ {
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok lazy.example.com" {
		t.Fatalf("body %q", body)
	}
	h := <-seen
	if xff := h.Get("X-Forwarded-For"); !strings.HasPrefix(xff, "203.0.113.7, ") {
		t.Fatalf("X-Forwarded-For %q", xff)
	}
	if h.Get("X-Forwarded-Proto") != "https" {
		t.Fatalf("X-Forwarded-Proto %q", h.Get("X-Forwarded-Proto"))
	}
	if len(w.woke) != 1 || w.woke[0] != "b2" {
		t.Fatalf("woke %v", w.woke)
	}

	// The public (builtin) handler does not trust client-supplied headers.
	rec := httptest.NewRecorder()
	r2 := httptest.NewRequest("GET", "http://lazy.example.com/", nil)
	r2.Header.Set("X-Forwarded-For", "6.6.6.6")
	p.ServeHTTP(rec, r2)
	if xff := (<-seen).Get("X-Forwarded-For"); strings.Contains(xff, "6.6.6.6") {
		t.Fatalf("builtin proxy passed a spoofed X-Forwarded-For: %q", xff)
	}
}

func TestTraefikDashboardRouter(t *testing.T) {
	cfg := roundTrip(t, TraefikConfig(nil, traefikSettings(), "fs.example.com", "http://172.17.0.1:8080"))
	h := cfg["http"].(map[string]any)
	r := h["routers"].(map[string]any)[DashboardRouter].(map[string]any)
	if r["rule"] != "Host(`fs.example.com`)" || r["tls"] == nil {
		t.Fatalf("dashboard router: %v", r)
	}
	if _, ok := h["routers"].(map[string]any)[DashboardRouter+"-http"]; !ok {
		t.Fatal("no HTTP to HTTPS redirect for the dashboard")
	}
	svc := h["services"].(map[string]any)[DashboardRouter].(map[string]any)
	if !strings.Contains(fmt.Sprint(svc), "http://172.17.0.1:8080") {
		t.Fatalf("dashboard service: %v", svc)
	}
}
