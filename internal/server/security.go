package server

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"firestarter/internal/store"
)

// ---------------- client address and scheme ----------------

func (s *Server) trustedProxy(a netip.Addr) bool {
	for _, c := range s.Store.Settings().Security.TrustedProxies {
		if p, err := netip.ParsePrefix(strings.TrimSpace(c)); err == nil && p.Contains(a.Unmap()) {
			return true
		}
		if ip, err := netip.ParseAddr(strings.TrimSpace(c)); err == nil && ip == a.Unmap() {
			return true
		}
	}
	return false
}

func remoteAddr(r *http.Request) netip.Addr {
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().Unmap()
	}
	a, _ := netip.ParseAddr(r.RemoteAddr)
	return a.Unmap()
}

// clientIP is the address of the browser or script: the connection's peer, or
// when that is a trusted proxy, the last address in X-Forwarded-For that is not
// one (earlier entries are whatever the client claimed).
func (s *Server) clientIP(r *http.Request) netip.Addr {
	ip := remoteAddr(r)
	if !ip.IsValid() || !s.trustedProxy(ip) {
		return ip
	}
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		ip = a.Unmap()
		if !s.trustedProxy(ip) {
			break
		}
	}
	return ip
}

// isHTTPS reports whether the browser reached the dashboard over TLS: directly
// (the built-in proxy terminates TLS in-process) or through a trusted proxy.
func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if ip := remoteAddr(r); ip.IsValid() && s.trustedProxy(ip) {
		return strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")
	}
	return false
}

// ---------------- security headers ----------------

// csp allows only the dashboard's own scripts, styles and connections, and
// forbids framing (clickjacking). Inline styles are used by the UI's markup.
const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
	"connect-src 'self'; font-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self' https:; frame-ancestors 'none'"

func (s *Server) securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		if !strings.HasPrefix(r.URL.Path, "/webhooks/") {
			hd.Set("X-Frame-Options", "DENY")
			hd.Set("Content-Security-Policy", csp)
		}
		if s.isHTTPS(r) {
			// No includeSubDomains: app domains below this one may be plain HTTP.
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(w, r)
	})
}

// ---------------- login throttling ----------------

// Per client address, one password attempt at a time, and after 5 failures a
// lockout that doubles with each further failure (30 s, 1 min, 2 min, ... up
// to an hour). IPv6 clients are grouped by /64, which one machine usually has.
const (
	freeAttempts = 5
	firstLockout = 30 * time.Second
	maxLockout   = time.Hour
)

type attempts struct {
	fails    int
	until    time.Time
	inflight bool
	last     time.Time
}

type limiter struct {
	mu  sync.Mutex
	m   map[netip.Prefix]*attempts
	now func() time.Time
}

func limitKey(ip netip.Addr) netip.Prefix {
	if !ip.IsValid() {
		return netip.Prefix{}
	}
	bits := 32
	if ip.Is6() {
		bits = 64
	}
	p, _ := ip.Prefix(bits)
	return p
}

// begin reserves an attempt; it returns how long to wait if none is allowed
// now. Every successful begin must be followed by end.
func (l *limiter) begin(ip netip.Addr) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[netip.Prefix]*attempts{}
	}
	now := l.now()
	if len(l.m) > 10000 {
		for k, a := range l.m {
			if !a.inflight && now.Sub(a.last) > 24*time.Hour {
				delete(l.m, k)
			}
		}
	}
	k := limitKey(ip)
	a := l.m[k]
	if a == nil {
		a = &attempts{}
		l.m[k] = a
	}
	if now.Before(a.until) {
		return a.until.Sub(now), false
	}
	if a.inflight {
		return time.Second, false
	}
	a.inflight, a.last = true, now
	return 0, true
}

func (l *limiter) end(ip netip.Addr, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := limitKey(ip)
	a := l.m[k]
	if a == nil {
		return
	}
	a.inflight = false
	if ok {
		delete(l.m, k)
		return
	}
	a.fails++
	if a.fails >= freeAttempts {
		d := firstLockout << min(a.fails-freeAttempts, 10)
		a.until = l.now().Add(min(d, maxLockout))
	}
}

// throttled runs check (a password or setup code comparison) under the
// limiter and answers 429 itself when the client must wait.
func (s *Server) throttled(w http.ResponseWriter, r *http.Request, check func() bool) bool {
	ip := s.clientIP(r)
	wait, ok := s.logins.begin(ip)
	if !ok {
		secs := int(wait.Round(time.Second) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(1, secs)))
		writeErr(w, http.StatusTooManyRequests, fmt.Errorf("too many failed attempts; try again in %s", wait.Round(time.Second)))
		return false
	}
	good := check()
	s.logins.end(ip, good)
	return good
}

// ---------------- setup code ----------------

// The first visitor of a fresh install sets the admin password. To keep that
// from being whoever finds the port first, setup needs a one-time code that
// only someone with access to the host can read.

func SetupCodePath(dataDir string) string { return filepath.Join(dataDir, "setup-code") }

// EnsureSetupCode returns the setup code, creating it if needed.
func EnsureSetupCode(dataDir string) (string, error) {
	p := SetupCodePath(dataDir)
	if raw, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(raw))) >= 8 {
		return strings.TrimSpace(string(raw)), nil
	}
	code := store.RandomSecret(10)
	if err := os.WriteFile(p, []byte(code+"\n"), 0o600); err != nil {
		return "", err
	}
	return code, nil
}

var errSetupCode = errors.New("wrong setup code: it is printed by the installer, in the log (journalctl -u firestarter) and by `firestarter setup-code`")

func (s *Server) setupCodeOK(code string) bool {
	if s.DataDir == "" {
		return false
	}
	raw, err := os.ReadFile(SetupCodePath(s.DataDir))
	want := strings.TrimSpace(string(raw))
	return err == nil && want != "" && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(code)), []byte(want)) == 1
}

// validateSecurity normalises the security, host-port and dashboard settings.
func validateSecurity(in *store.Settings, apps []store.App) error {
	sec := &in.Security
	var proxies []string
	for _, c := range sec.TrustedProxies {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, err := netip.ParsePrefix(c); err != nil {
			if _, err := netip.ParseAddr(c); err != nil {
				return fmt.Errorf("trusted proxy %q is not an address or CIDR", c)
			}
		}
		proxies = append(proxies, c)
	}
	sec.TrustedProxies = proxies
	sec.JailerBin, sec.BuildUser, sec.BuildkitHost = strings.TrimSpace(sec.JailerBin), strings.TrimSpace(sec.BuildUser), strings.TrimSpace(sec.BuildkitHost)
	if sec.JailerBin == "" {
		sec.JailerBin = "jailer"
	}
	if sec.JailUIDBase < 1000 || sec.JailUIDBase > 1<<31-70000 {
		return errors.New("the first jail uid must be between 1000 and 2147413647")
	}
	if strings.HasPrefix(sec.BuildUser, "-") || strings.ContainsAny(sec.BuildUser, " :/") {
		return errors.New("invalid build user name")
	}
	for _, p := range in.Network.HostPorts {
		if p <= 0 || p > 65535 {
			return fmt.Errorf("host port %d is out of range", p)
		}
	}
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(in.Proxy.DashboardDomain), "."))
	if d != "" && !domainRe.MatchString(d) {
		return fmt.Errorf("dashboard domain %q is not a domain name", d)
	}
	for _, a := range apps {
		for _, ad := range a.Net.Domains {
			if d != "" && strings.EqualFold(ad, d) {
				return fmt.Errorf("%s is already the domain of app %s", d, a.Name)
			}
		}
	}
	in.Proxy.DashboardDomain = d
	in.Proxy.Traefik.DashboardURL = strings.TrimRight(strings.TrimSpace(in.Proxy.Traefik.DashboardURL), "/")
	if u := in.Proxy.Traefik.DashboardURL; u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return errors.New("the dashboard URL for Traefik must start with http:// or https://")
	}
	return nil
}
