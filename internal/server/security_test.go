package server

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"firestarter/internal/store"
)

func testServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{Store: st, DataDir: dir, UI: os.DirFS(dir)}
	return s, s.Handler()
}

func post(h http.Handler, path, body, remote string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestSetupNeedsCode(t *testing.T) {
	s, h := testServer(t)
	code, err := EnsureSetupCode(s.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(SetupCodePath(s.DataDir)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("setup code file mode %v", fi.Mode())
	}
	if w := post(h, "/api/setup", `{"password":"correct horse"}`, "203.0.113.9:1000"); w.Code != 403 {
		t.Fatalf("setup without code: %d %s", w.Code, w.Body)
	}
	if w := post(h, "/api/setup", `{"code":"nope","password":"correct horse"}`, "203.0.113.9:1000"); w.Code != 403 {
		t.Fatalf("setup with wrong code: %d", w.Code)
	}
	w := post(h, "/api/setup", `{"code":"`+code+`","password":"correct horse"}`, "203.0.113.9:1000")
	if w.Code != 200 {
		t.Fatalf("setup with code: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(SetupCodePath(s.DataDir)); !os.IsNotExist(err) {
		t.Fatal("setup code survives setup")
	}
	if w := post(h, "/api/setup", `{"code":"`+code+`","password":"other password"}`, "203.0.113.9:1000"); w.Code != 409 {
		t.Fatalf("second setup: %d", w.Code)
	}
}

func TestLoginLockout(t *testing.T) {
	s, h := testServer(t)
	code, _ := EnsureSetupCode(s.DataDir)
	post(h, "/api/setup", `{"code":"`+code+`","password":"correct horse"}`, "198.51.100.1:1")
	now := time.Now()
	s.logins.now = func() time.Time { return now }

	attacker := "203.0.113.7:4000"
	for i := 0; i < freeAttempts; i++ {
		if w := post(h, "/api/login", `{"password":"guess"}`, attacker); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	w := post(h, "/api/login", `{"password":"correct horse"}`, attacker)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("locked out client got %d (Retry-After %q)", w.Code, w.Header().Get("Retry-After"))
	}
	// Another address is not affected.
	if w := post(h, "/api/login", `{"password":"correct horse"}`, "198.51.100.1:1"); w.Code != 200 {
		t.Fatalf("other client: %d", w.Code)
	}
	// The lockout ends, and doubles with the next failure.
	now = now.Add(firstLockout + time.Second)
	if w := post(h, "/api/login", `{"password":"guess"}`, attacker); w.Code != 401 {
		t.Fatalf("after lockout: %d", w.Code)
	}
	now = now.Add(firstLockout + time.Second)
	if w := post(h, "/api/login", `{"password":"correct horse"}`, attacker); w.Code != 429 {
		t.Fatalf("second lockout should be longer: %d", w.Code)
	}
	now = now.Add(2 * firstLockout)
	if w := post(h, "/api/login", `{"password":"correct horse"}`, attacker); w.Code != 200 {
		t.Fatalf("correct password after lockout: %d", w.Code)
	}
}

// Parallel guesses from one address are serialised, so they cannot all slip
// in before the first failure is counted.
func TestLoginParallelGuesses(t *testing.T) {
	s, h := testServer(t)
	code, _ := EnsureSetupCode(s.DataDir)
	post(h, "/api/setup", `{"code":"`+code+`","password":"correct horse"}`, "198.51.100.1:1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	checked := 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := post(h, "/api/login", `{"password":"guess"}`, "203.0.113.7:4000"); w.Code == 401 {
				mu.Lock()
				checked++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if checked > freeAttempts {
		t.Fatalf("%d of 40 parallel guesses were checked", checked)
	}
}

func TestForwardedHeadersOnlyFromTrustedProxies(t *testing.T) {
	s, _ := testServer(t)
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.7:1"
	r.Header.Set("X-Forwarded-For", "10.0.0.1")
	r.Header.Set("X-Forwarded-Proto", "https")
	if s.clientIP(r) != netip.MustParseAddr("203.0.113.7") || s.isHTTPS(r) {
		t.Fatal("headers from an untrusted peer were believed")
	}
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", "198.51.100.4, 203.0.113.7")
	if got := s.clientIP(r); got != netip.MustParseAddr("203.0.113.7") || !s.isHTTPS(r) {
		t.Fatalf("behind a local proxy: %v https=%v", got, s.isHTTPS(r))
	}
}

func TestSecurityHeadersAndSecureCookie(t *testing.T) {
	s, h := testServer(t)
	code, _ := EnsureSetupCode(s.DataDir)
	w := post(h, "/api/setup", `{"code":"`+code+`","password":"correct horse"}`, "127.0.0.1:5", "X-Forwarded-Proto", "https")
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	c := w.Result().Cookies()
	if len(c) != 1 || !c[0].Secure || !c[0].HttpOnly {
		t.Fatalf("session cookie behind an HTTPS proxy: %+v", c)
	}
	for k, want := range map[string]string{"X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Strict-Transport-Security": "max-age"} {
		if !strings.Contains(w.Header().Get(k), want) {
			t.Errorf("%s = %q", k, w.Header().Get(k))
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("no CSP")
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	s, h := testServer(t)
	code, _ := EnsureSetupCode(s.DataDir)
	stolen := post(h, "/api/setup", `{"code":"`+code+`","password":"correct horse"}`, "127.0.0.1:5").Result().Cookies()[0]
	mine := post(h, "/api/login", `{"password":"correct horse"}`, "127.0.0.1:5").Result().Cookies()[0]
	r := httptest.NewRequest("POST", "/api/password", strings.NewReader(`{"current":"correct horse","new":"battery staple"}`))
	r.AddCookie(mine)
	r.RemoteAddr = "127.0.0.1:5"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("change password: %d %s", w.Code, w.Body)
	}
	if s.Store.ValidSession(stolen.Value) || s.Store.ValidSession(mine.Value) {
		t.Fatal("old sessions still valid")
	}
	if fresh := w.Result().Cookies(); len(fresh) != 1 || !s.Store.ValidSession(fresh[0].Value) {
		t.Fatal("the browser that changed the password lost its session")
	}
}
