// Package notify delivers FireStarter events to Telegram and to a plain
// webhook. Delivery is asynchronous and retried a few times; failures are
// logged and kept for the settings page, never propagated to the caller.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"firestarter/internal/store"
)

type Kind string

const (
	DeploySucceeded Kind = "deploy.succeeded"
	DeployFailed    Kind = "deploy.failed"
	Crashed         Kind = "app.crashed"
	CrashLoop       Kind = "app.crash_loop"
	Unhealthy       Kind = "app.unhealthy"
	Recovered       Kind = "app.recovered"
	DiskLow         Kind = "host.disk_low"
	Test            Kind = "test"
)

// Event is what is sent; the webhook receives it as JSON.
type Event struct {
	Kind       Kind        `json:"event"`
	Title      string      `json:"title"`   // one line, e.g. "web-frontend deployed"
	Message    string      `json:"message"` // details, may span lines
	App        *AppRef     `json:"app,omitempty"`
	Deployment *Deployment `json:"deployment,omitempty"`
	URL        string      `json:"url,omitempty"` // dashboard link
	Time       time.Time   `json:"time"`
	Host       string      `json:"host,omitempty"`
}

type AppRef struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Group string `json:"group,omitempty"`
}

type Deployment struct {
	ID      string `json:"id"`
	Commit  string `json:"commit,omitempty"`
	Message string `json:"message,omitempty"`
	Trigger string `json:"trigger,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Status of the most recent delivery per channel, for the settings page.
type Status struct {
	At    time.Time `json:"at"`
	OK    bool      `json:"ok"`
	Error string    `json:"error,omitempty"`
	Event Kind      `json:"event"`
}

type Notifier struct {
	Settings func() store.Settings
	// AppConfig returns an app's own notification configuration, or nil
	// when the app uses the system configuration.
	AppConfig func(appID string) *store.NotifySettings
	Host      string // hostname shown in messages
	Client    *http.Client
	// TelegramAPI is the Bot API base URL; replaced in tests.
	TelegramAPI string

	mu     sync.Mutex
	status map[string]Status // Scope(app) + "telegram" / "webhook"
	queue  chan queued
	once   sync.Once
}

func New(settings func() store.Settings, host string) *Notifier {
	return &Notifier{Settings: settings, Host: host, Client: &http.Client{Timeout: 15 * time.Second}, TelegramAPI: "https://api.telegram.org"}
}

// Enabled reports whether events of this kind are wanted at all.
func Enabled(ev store.NotifyEvents, k Kind) bool {
	switch k {
	case DeploySucceeded:
		return ev.DeploySucceeded
	case DeployFailed:
		return ev.DeployFailed
	case Crashed, CrashLoop:
		return ev.Crashed
	case Unhealthy, Recovered:
		return ev.Unhealthy
	case DiskLow:
		return ev.DiskLow
	}
	return true
}

type queued struct {
	e     Event
	cfg   store.NotifySettings
	scope string
}

// Scope prefixes the delivery status keys of an app with its own
// configuration; "" is the system configuration.
func Scope(appID string) string {
	if appID == "" {
		return ""
	}
	return "app:" + appID + ":"
}

// config picks where an event goes: the app's own configuration when it has
// one, otherwise the system configuration.
func (n *Notifier) config(e Event) (store.NotifySettings, string) {
	if e.App != nil && n.AppConfig != nil {
		if c := n.AppConfig(e.App.ID); c != nil {
			return *c, Scope(e.App.ID)
		}
	}
	return n.Settings().Notify, ""
}

// Send queues an event for delivery to every enabled channel. It never blocks
// for long: when the queue is full the event is dropped and logged.
func (n *Notifier) Send(e Event) {
	if n == nil {
		return
	}
	cfg, scope := n.config(e)
	if !Enabled(cfg.Events, e.Kind) || (!cfg.Telegram.Enabled && !cfg.Webhook.Enabled) {
		return
	}
	n.once.Do(func() {
		n.queue = make(chan queued, 256)
		go n.loop()
	})
	select {
	case n.queue <- queued{e, cfg, scope}:
	default:
		log.Printf("notify: queue full, dropped %s", e.Kind)
	}
}

func (n *Notifier) loop() {
	for q := range n.queue {
		e, cfg := q.e, q.cfg
		n.fill(&e, n.Settings())
		if cfg.Telegram.Enabled {
			n.deliver(q.scope+"telegram", e, func() error { return n.telegram(cfg.Telegram, e) })
		}
		if cfg.Webhook.Enabled {
			n.deliver(q.scope+"webhook", e, func() error { return n.webhook(cfg.Webhook, e) })
		}
	}
}

func (n *Notifier) fill(e *Event, s store.Settings) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if e.Host == "" {
		e.Host = n.Host
	}
	if strings.HasPrefix(e.URL, "/") {
		e.URL = strings.TrimRight(s.PublicURL, "/") + e.URL
	}
}

func (n *Notifier) deliver(channel string, e Event, send func() error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*attempt) * 5 * time.Second)
		}
		if err = send(); err == nil {
			break
		}
		var perm permanent
		if errors.As(err, &perm) {
			break
		}
	}
	n.record(channel, e.Kind, err)
	if err != nil {
		log.Printf("notify %s: %s: %v", channel, e.Kind, err)
	}
}

func (n *Notifier) record(channel string, k Kind, err error) {
	st := Status{At: time.Now(), OK: err == nil, Event: k}
	if err != nil {
		st.Error = err.Error()
	}
	n.mu.Lock()
	if n.status == nil {
		n.status = map[string]Status{}
	}
	n.status[channel] = st
	n.mu.Unlock()
}

// Statuses returns the last delivery per channel ("telegram", "webhook") of
// one scope: the system configuration ("") or Scope(appID).
func (n *Notifier) Statuses(scope string) map[string]Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]Status{}
	for k, v := range n.status {
		if ch, ok := strings.CutPrefix(k, scope); ok && !strings.Contains(ch, ":") {
			out[ch] = v
		}
	}
	return out
}

// Test sends a test event synchronously to cfg (which may be unsaved), so the
// page can show the result right away. app is set for an app's own
// configuration and shows up in the message.
func (n *Notifier) Test(s store.Settings, cfg store.NotifySettings, channel string, app *AppRef) error {
	e := Event{Kind: Test, Title: "FireStarter test notification", Message: "If you can read this, notifications work.", URL: "/"}
	scope := ""
	if app != nil {
		e.App, e.URL, scope = app, "/apps/"+app.ID, Scope(app.ID)
		e.Message = "If you can read this, notifications for " + app.Name + " work."
	}
	n.fill(&e, s)
	var err error
	switch channel {
	case "telegram":
		err = n.telegram(cfg.Telegram, e)
	case "webhook":
		err = n.webhook(cfg.Webhook, e)
	default:
		return fmt.Errorf("unknown channel %q", channel)
	}
	n.record(scope+channel, Test, err)
	return err
}

// permanent errors are not retried (bad token, unknown chat, 4xx).
type permanent struct{ error }

func (n *Notifier) telegram(t store.TelegramNotify, e Event) error {
	if t.BotToken == "" || t.ChatID == "" {
		return permanent{errors.New("bot token and chat id are required")}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s <b>%s</b>", icon(e.Kind), html.EscapeString(e.Title))
	if e.Message != "" {
		fmt.Fprintf(&b, "\n%s", html.EscapeString(e.Message))
	}
	if e.Deployment != nil && e.Deployment.Error != "" {
		msg := e.Deployment.Error
		if len(msg) > 600 {
			msg = msg[:600] + "…"
		}
		fmt.Fprintf(&b, "\n<pre>%s</pre>", html.EscapeString(msg))
	}
	if e.URL != "" && strings.HasPrefix(e.URL, "http") {
		fmt.Fprintf(&b, "\n<a href=\"%s\">Open in FireStarter</a>", html.EscapeString(e.URL))
	}
	if e.Host != "" {
		fmt.Fprintf(&b, "\n<i>%s</i>", html.EscapeString(e.Host))
	}
	body, _ := json.Marshal(map[string]any{
		"chat_id": t.ChatID, "text": b.String(), "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
	})
	url := strings.TrimRight(n.TelegramAPI, "/") + "/bot" + t.BotToken + "/sendMessage"
	resp, err := n.post(url, body, nil)
	if err != nil {
		// The URL contains the token; never let it reach logs or the UI.
		return errors.New(strings.ReplaceAll(err.Error(), t.BotToken, "<token>"))
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&r)
	if !r.OK {
		err := fmt.Errorf("telegram: %s (HTTP %d)", r.Description, resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 429 {
			return permanent{err}
		}
		return err
	}
	return nil
}

func (n *Notifier) webhook(w store.WebhookNotify, e Event) error {
	if w.URL == "" {
		return permanent{errors.New("URL is required")}
	}
	body, _ := json.Marshal(e)
	hdr := map[string]string{"X-FireStarter-Event": string(e.Kind)}
	if w.Secret != "" {
		hdr["X-FireStarter-Signature"] = "sha256=" + Sign(w.Secret, body)
	}
	resp, err := n.post(w.URL, body, hdr)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		err := fmt.Errorf("webhook answered HTTP %d", resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 429 {
			return permanent{err}
		}
		return err
	}
	return nil
}

// Sign returns the hex HMAC-SHA256 of body, as sent in X-FireStarter-Signature.
func Sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (n *Notifier) post(url string, body []byte, hdr map[string]string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, permanent{err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "FireStarter")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := n.Client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{resp.Body, cancel}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelBody) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

func icon(k Kind) string {
	switch k {
	case DeploySucceeded, Recovered:
		return "✅"
	case DeployFailed, CrashLoop:
		return "❌"
	case Crashed, Unhealthy:
		return "⚠️"
	case DiskLow:
		return "💾"
	}
	return "🔥"
}
