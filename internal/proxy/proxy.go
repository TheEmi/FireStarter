// Package proxy is a host-name based reverse proxy that routes app domains to
// the guest IP of the app's VM, with optional automatic TLS via ACME.
package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"firestarter/internal/store"
)

type Route struct {
	Target string // ip:port
	AppID  string
	Port   int // guest port
}

// Waker starts scaled-to-zero apps on demand.
type Waker interface {
	// Hold marks a request in flight until the returned function is called.
	Hold(appID string) func()
	// Wake returns once the app accepts connections on the guest port.
	Wake(ctx context.Context, appID string, port int) error
}

type Proxy struct {
	dataDir string
	routes  func() map[string]Route
	Waker   Waker // optional
	// Dashboard serves ProxySettings.DashboardDomain on the built-in
	// listeners (TLS from Let's Encrypt when ACME is on).
	Dashboard http.Handler

	mu      sync.Mutex
	servers []*http.Server
	cur     store.ProxySettings
}

func New(dataDir string, routes func() map[string]Route) *Proxy {
	return &Proxy{dataDir: dataDir, routes: routes}
}

func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) { p.serve(w, r, false) }

// trusted is the handler of the wake endpoint in Traefik mode: requests come
// from Traefik, so its X-Forwarded-* headers are kept instead of replaced.
type trusted struct{ p *Proxy }

func (t trusted) ServeHTTP(w http.ResponseWriter, r *http.Request) { t.p.serve(w, r, true) }

// dashboardDomain is the domain the dashboard is served on, if any.
func (p *Proxy) dashboardDomain() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return hostOnly(p.cur.DashboardDomain)
}

func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, trustForwarded bool) {
	host := hostOnly(r.Host)
	if !trustForwarded && p.Dashboard != nil {
		if d := p.dashboardDomain(); d != "" && host == d {
			p.Dashboard.ServeHTTP(w, r)
			return
		}
	}
	rt, ok := p.routes()[host]
	if !ok {
		http.Error(w, "no application is configured for "+host, http.StatusNotFound)
		return
	}
	if p.Waker != nil {
		release := p.Waker.Hold(rt.AppID)
		defer release()
		if err := p.Waker.Wake(r.Context(), rt.AppID, rt.Port); err != nil {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "application unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	target := &url.URL{Scheme: "http", Host: rt.Target}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			if trustForwarded {
				if prior := pr.In.Header.Values("X-Forwarded-For"); len(prior) > 0 {
					pr.Out.Header.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+pr.Out.Header.Get("X-Forwarded-For"))
				}
				for _, h := range []string{"X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-Port"} {
					if v := pr.In.Header.Get(h); v != "" {
						pr.Out.Header.Set(h, v)
					}
				}
			}
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "application unavailable: "+err.Error(), http.StatusBadGateway)
		},
		FlushInterval: -1,
	}
	rp.ServeHTTP(w, r)
}

// Apply (re)starts listeners to match the settings. It is a no-op if nothing changed.
func (p *Proxy) Apply(ps store.ProxySettings) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cur == ps && (len(p.servers) > 0 || !ps.Enabled) {
		return nil
	}
	for _, s := range p.servers {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		s.Shutdown(ctx)
		cancel()
	}
	p.servers = nil
	p.cur = ps
	if !ps.Enabled {
		return nil
	}
	if !ps.Builtin() {
		// Traefik serves the domains; only the wake endpoint is ours.
		if ps.Traefik.WakeListen == "" {
			return nil
		}
		ln, err := net.Listen("tcp", ps.Traefik.WakeListen)
		if err != nil {
			return fmt.Errorf("wake endpoint for Traefik: %w", err)
		}
		srv := &http.Server{Handler: trusted{p}, ReadHeaderTimeout: 15 * time.Second}
		p.servers = append(p.servers, srv)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("wake endpoint %s: %v", ps.Traefik.WakeListen, err)
			}
		}()
		return nil
	}

	var handler http.Handler = p
	var tlsCfg *tls.Config
	if ps.ACME {
		m := &autocert.Manager{
			Prompt: autocert.AcceptTOS,
			Cache:  autocert.DirCache(filepath.Join(p.dataDir, "certs")),
			Email:  ps.ACMEEmail,
			HostPolicy: func(_ context.Context, host string) error {
				if _, ok := p.routes()[hostOnly(host)]; ok {
					return nil
				}
				if d := hostOnly(ps.DashboardDomain); d != "" && hostOnly(host) == d {
					return nil
				}
				return fmt.Errorf("host %q is not configured", host)
			},
		}
		tlsCfg = m.TLSConfig()
		// HTTP serves ACME challenges and redirects everything else to HTTPS.
		handler = m.HTTPHandler(nil)
	}

	listen := func(addr string, h http.Handler, tc *tls.Config) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: h, TLSConfig: tc, ReadHeaderTimeout: 15 * time.Second}
		p.servers = append(p.servers, srv)
		go func() {
			var err error
			if tc != nil {
				err = srv.ServeTLS(ln, "", "")
			} else {
				err = srv.Serve(ln)
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("proxy %s: %v", addr, err)
			}
		}()
		return nil
	}
	if ps.HTTPAddr != "" {
		if err := listen(ps.HTTPAddr, handler, nil); err != nil {
			return fmt.Errorf("proxy http listener: %w", err)
		}
	}
	if ps.ACME && ps.HTTPSAddr != "" {
		if err := listen(ps.HTTPSAddr, p, tlsCfg); err != nil {
			return fmt.Errorf("proxy https listener: %w", err)
		}
	}
	return nil
}
