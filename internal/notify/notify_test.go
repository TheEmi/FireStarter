package notify

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"firestarter/internal/store"
)

func TestWebhookAndTelegram(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]byte{}
	hdrs := map[string]http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path], hdrs[r.URL.Path] = b, r.Header.Clone()
		mu.Unlock()
		if strings.Contains(r.URL.Path, "badtoken") {
			w.WriteHeader(401)
			w.Write([]byte(`{"ok":false,"description":"Unauthorized"}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	s := store.DefaultSettings()
	s.PublicURL = "https://fs.example"
	s.Notify.Telegram = store.TelegramNotify{Enabled: true, BotToken: "123:abc", ChatID: "42"}
	s.Notify.Webhook = store.WebhookNotify{Enabled: true, URL: srv.URL + "/hook", Secret: "shh"}
	n := New(func() store.Settings { return s }, "host1")
	n.TelegramAPI = srv.URL

	n.Send(Event{Kind: DeployFailed, Title: "web <b> failed", App: &AppRef{ID: "a1", Name: "web"},
		Deployment: &Deployment{ID: "d1", Error: "boom"}, URL: "/apps/a1/deployments?d=d1"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n2 := len(got)
		mu.Unlock()
		if n2 == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	hook := got["/hook"]
	hookHdr := hdrs["/hook"]
	tgBody := got["/bot123:abc/sendMessage"]
	mu.Unlock()

	var e Event
	if err := json.Unmarshal(hook, &e); err != nil || e.Kind != DeployFailed || e.URL != "https://fs.example/apps/a1/deployments?d=d1" || e.Host != "host1" {
		t.Fatalf("webhook body: %s %v", hook, err)
	}
	if sig := hookHdr.Get("X-FireStarter-Signature"); sig != "sha256="+Sign("shh", hook) {
		t.Fatalf("signature %q", sig)
	}
	if hookHdr.Get("X-FireStarter-Event") != "deploy.failed" {
		t.Fatal("event header")
	}

	var tg map[string]any
	json.Unmarshal(tgBody, &tg)
	text, _ := tg["text"].(string)
	if tg["chat_id"] != "42" || tg["parse_mode"] != "HTML" || !strings.Contains(text, "web &lt;b&gt; failed") || !strings.Contains(text, "<pre>boom</pre>") {
		t.Fatalf("telegram body: %v", tg)
	}

	// Errors never leak the bot token, and 4xx is not retried.
	s.Notify.Telegram.BotToken = "badtoken"
	start := time.Now()
	err := n.Test(s, s.Notify, "telegram", nil)
	if err == nil || strings.Contains(err.Error(), "badtoken") || !strings.Contains(err.Error(), "Unauthorized") || time.Since(start) > 2*time.Second {
		t.Fatalf("telegram error: %v", err)
	}
	if st := n.Statuses("")["telegram"]; st.OK || st.Event != Test {
		t.Fatalf("status %+v", st)
	}
}

func TestDisabledEventsAreNotSent(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	s := store.DefaultSettings()
	s.Notify.Webhook = store.WebhookNotify{Enabled: true, URL: srv.URL}
	s.Notify.Events.DeploySucceeded = false
	n := New(func() store.Settings { return s }, "")
	n.Send(Event{Kind: DeploySucceeded})
	time.Sleep(100 * time.Millisecond)
	if hits != 0 {
		t.Fatal("disabled event was sent")
	}
}

func TestAppConfigOverridesSystem(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e Event
		json.NewDecoder(r.Body).Decode(&e)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], e.Title)
		mu.Unlock()
	}))
	defer srv.Close()
	s := store.DefaultSettings()
	s.Notify.Webhook = store.WebhookNotify{Enabled: true, URL: srv.URL + "/system"}
	appCfg := store.NotifySettings{Webhook: store.WebhookNotify{Enabled: true, URL: srv.URL + "/team"},
		Events: store.NotifyEvents{DeployFailed: true}} // only failures
	n := New(func() store.Settings { return s }, "host")
	n.AppConfig = func(id string) *store.NotifySettings {
		if id == "custom" {
			return &appCfg
		}
		return nil
	}
	n.Send(Event{Kind: DeployFailed, Title: "custom failed", App: &AppRef{ID: "custom"}})
	n.Send(Event{Kind: DeploySucceeded, Title: "custom ok", App: &AppRef{ID: "custom"}}) // filtered by the app's events
	n.Send(Event{Kind: DeployFailed, Title: "plain failed", App: &AppRef{ID: "plain"}})
	n.Send(Event{Kind: DiskLow, Title: "disk"})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(got["/team"])+len(got["/system"]) >= 3
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(got["/team"]) != "[custom failed]" || fmt.Sprint(got["/system"]) != "[plain failed disk]" {
		t.Fatalf("deliveries: %v", got)
	}
	if st := n.Statuses(Scope("custom"))["webhook"]; !st.OK {
		t.Fatalf("app status %+v", st)
	}
	if _, ok := n.Statuses("")["webhook"]; !ok {
		t.Fatal("system status missing")
	}
}
