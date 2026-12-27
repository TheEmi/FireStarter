package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"firestarter/internal/gitsrc"
	"firestarter/internal/store"
	"firestarter/internal/webhook"
)

type sourceView struct {
	store.Source
	HasPrivateKey bool   `json:"has_private_key"`
	HasToken      bool   `json:"has_token"`
	WebhookURL    string `json:"webhook_url"`
}

func (s *Server) sourceView(src store.Source) sourceView {
	v := sourceView{Source: src, HasPrivateKey: src.PrivateKey != "", HasToken: src.Token != ""}
	v.PrivateKey, v.Token = "", ""
	v.WebhookURL = strings.TrimRight(s.Store.Settings().PublicURL, "/") + "/webhooks/source/" + src.ID
	return v
}

func (s *Server) listSources(w http.ResponseWriter, r *http.Request) {
	srcs, err := s.Store.Sources()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	out := make([]sourceView, 0, len(srcs))
	for _, src := range srcs {
		out = append(out, s.sourceView(src))
	}
	writeJSON(w, 200, out)
}

func normalizeSource(src *store.Source) error {
	src.Name = strings.TrimSpace(src.Name)
	if src.Name == "" {
		return errors.New("name is required")
	}
	src.BaseURL = strings.TrimRight(strings.TrimSpace(src.BaseURL), "/")
	src.APIURL = strings.TrimRight(strings.TrimSpace(src.APIURL), "/")
	switch src.Kind {
	case store.SourceGitHubApp, store.SourceGitHub:
		if src.BaseURL == "" {
			src.BaseURL = "https://github.com"
		}
		if src.APIURL == "" {
			if src.BaseURL == "https://github.com" {
				src.APIURL = "https://api.github.com"
			} else {
				src.APIURL = src.BaseURL + "/api/v3" // GitHub Enterprise Server
			}
		}
	case store.SourceForgejo:
		if src.BaseURL == "" {
			return errors.New("base URL of the Forgejo instance is required")
		}
		if src.APIURL == "" {
			src.APIURL = src.BaseURL + "/api/v1"
		}
	default:
		return errors.New("kind must be github_app, github or forgejo")
	}
	return nil
}

func (s *Server) createSource(w http.ResponseWriter, r *http.Request) {
	var src store.Source
	if err := readJSON(r, &src); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := normalizeSource(&src); err != nil {
		writeErr(w, 400, err)
		return
	}
	src.ID, src.CreatedAt = store.NewID(), time.Now()
	if src.WebhookSecret == "" {
		src.WebhookSecret = store.RandomSecret(20)
	}
	if err := s.Store.PutSource(src); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 201, s.sourceView(src))
}

func (s *Server) updateSource(w http.ResponseWriter, r *http.Request) {
	cur, err := s.Store.Source(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	in := cur
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	in.ID, in.CreatedAt = cur.ID, cur.CreatedAt
	// Secrets are write-only: an empty value keeps the stored one.
	if in.PrivateKey == "" {
		in.PrivateKey = cur.PrivateKey
	}
	if in.Token == "" {
		in.Token = cur.Token
	}
	if in.WebhookSecret == "" {
		in.WebhookSecret = cur.WebhookSecret
	}
	if err := normalizeSource(&in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.Store.PutSource(in); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, s.sourceView(in))
}

func (s *Server) deleteSource(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	apps, _ := s.Store.Apps()
	for _, a := range apps {
		if a.SourceID == id {
			writeErr(w, 409, fmt.Errorf("source is used by app %s", a.Name))
			return
		}
	}
	s.Store.DeleteSource(id)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) testSource(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.Source(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	switch src.Kind {
	case store.SourceGitHubApp:
		slug, err := gitsrc.AppInfo(ctx, src)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, map[string]string{"message": "authenticated as GitHub App " + slug})
	default:
		repos, err := gitsrc.ListRepos(ctx, src)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		writeJSON(w, 200, map[string]string{"message": fmt.Sprintf("token works, %d repositories visible", len(repos))})
	}
}

func (s *Server) sourceRepos(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.Source(r.PathValue("id"))
	if err != nil {
		writeErr(w, errStatus(err), err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	repos, err := gitsrc.ListRepos(ctx, src)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, repos)
}

// githubManifest starts the GitHub App manifest flow: it creates a pending
// source and returns the form the browser must POST to GitHub.
func (s *Server) githubManifest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		Org     string `json:"org"`
		BaseURL string `json:"base_url"`
	}
	readJSON(r, &req)
	settings := s.Store.Settings()
	pub := strings.TrimRight(settings.PublicURL, "/")
	if pub == "" || strings.Contains(pub, "localhost") || strings.Contains(pub, "127.0.0.1") {
		writeErr(w, 400, errors.New("set a public URL reachable by GitHub in Settings first (webhooks need it)"))
		return
	}
	src := store.Source{ID: store.NewID(), Name: req.Name, Kind: store.SourceGitHubApp, BaseURL: req.BaseURL, CreatedAt: time.Now()}
	if src.Name == "" {
		src.Name = "firestarter-" + src.ID[:6]
	}
	if err := normalizeSource(&src); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.Store.PutSource(src); err != nil {
		writeErr(w, 500, err)
		return
	}
	manifest := map[string]any{
		"name":                src.Name,
		"url":                 pub,
		"hook_attributes":     map[string]any{"url": pub + "/webhooks/source/" + src.ID, "active": true},
		"redirect_url":        pub + "/api/github-app/callback",
		"public":              false,
		"default_permissions": map[string]string{"contents": "read", "metadata": "read"},
		"default_events":      []string{"push"},
	}
	raw, _ := json.Marshal(manifest)
	action := src.BaseURL + "/settings/apps/new"
	if req.Org != "" {
		action = src.BaseURL + "/organizations/" + url.PathEscape(req.Org) + "/settings/apps/new"
	}
	writeJSON(w, 200, map[string]string{"action": action + "?state=" + src.ID, "manifest": string(raw), "source_id": src.ID})
}

func (s *Server) githubCallback(w http.ResponseWriter, r *http.Request) {
	code, state := r.URL.Query().Get("code"), r.URL.Query().Get("state")
	src, err := s.Store.Source(state)
	if err != nil || code == "" || src.Kind != store.SourceGitHubApp || src.AppID != "" {
		http.Error(w, "invalid or already completed GitHub App setup", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	creds, err := gitsrc.ManifestConversion(ctx, src.APIURL, code)
	if err != nil {
		http.Error(w, html.EscapeString(err.Error()), 502)
		return
	}
	src.AppID = fmt.Sprint(creds.ID)
	src.AppSlug = creds.Slug
	src.PrivateKey = creds.PEM
	src.WebhookSecret = creds.WebhookSecret
	s.Store.PutSource(src)
	// Send the user on to install the app on their repositories.
	install := src.BaseURL + "/apps/" + creds.Slug + "/installations/new"
	if creds.HTMLURL != "" {
		install = creds.HTMLURL + "/installations/new"
	}
	http.Redirect(w, r, "/sources?created="+src.ID+"&install="+url.QueryEscape(install), http.StatusFound)
}

// ---------------- webhooks ----------------

func readBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, 10<<20))
}

// payloadOf returns the JSON payload; GitHub can deliver it form-encoded
// (payload=...). The signature always covers the raw body, so call this after Verify.
func payloadOf(r *http.Request, body []byte) []byte {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if q, err := url.ParseQuery(string(body)); err == nil {
			return []byte(q.Get("payload"))
		}
	}
	return body
}

func branchOf(a store.App) string {
	if a.Branch == "" {
		return "main"
	}
	return a.Branch
}

// appWebhook handles a repository webhook pointed at one app (GitHub or Forgejo).
func (s *Server) appWebhook(w http.ResponseWriter, r *http.Request) {
	app, err := s.Store.App(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, errors.New("unknown app"))
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	provider, event := webhook.Detect(r.Header)
	if provider == "" {
		writeErr(w, 400, errors.New("not a GitHub or Forgejo webhook"))
		return
	}
	if err := webhook.Verify(r.Header, body, app.WebhookSecret); err != nil {
		writeErr(w, 401, err)
		return
	}
	if event == "ping" {
		writeJSON(w, 200, map[string]string{"message": "pong"})
		return
	}
	if event != "push" {
		writeJSON(w, 202, map[string]string{"message": "ignored event " + event})
		return
	}
	push, err := webhook.Parse(provider, event, payloadOf(r, body))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	d, msg := s.handlePush(app, push)
	if d == nil {
		writeJSON(w, 202, map[string]string{"message": msg})
		return
	}
	writeJSON(w, 201, map[string]string{"message": msg, "deployment": d.ID})
}

func (s *Server) handlePush(app store.App, push webhook.Push) (*store.Deployment, string) {
	if push.Deleted || push.Branch == "" {
		return nil, "ignored: branch deleted or not a branch push"
	}
	if push.Branch != branchOf(app) {
		return nil, fmt.Sprintf("ignored: push to %s, app tracks %s", push.Branch, branchOf(app))
	}
	if !app.AutoDeploy {
		return nil, "ignored: auto deploy is disabled for " + app.Name
	}
	d, err := s.Deploy.Deploy(app.ID, "webhook:"+string(push.Provider), push.Commit, push.Message)
	if err != nil {
		return nil, "deploy failed: " + err.Error()
	}
	log.Printf("webhook: deploying %s at %s", app.Name, push.Commit)
	return &d, "deploying " + app.Name
}

// sourceWebhook handles webhooks configured at the source level: the GitHub App
// webhook, or an organisation/user-wide Forgejo webhook. Every app of that
// source tracking the pushed repository and branch is deployed.
func (s *Server) sourceWebhook(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.Source(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, errors.New("unknown source"))
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	provider, event := webhook.Detect(r.Header)
	if provider == "" {
		writeErr(w, 400, errors.New("not a GitHub or Forgejo webhook"))
		return
	}
	if err := webhook.Verify(r.Header, body, src.WebhookSecret); err != nil {
		writeErr(w, 401, err)
		return
	}
	if event != "push" {
		writeJSON(w, 200, map[string]string{"message": "ok (" + event + ")"})
		return
	}
	push, err := webhook.Parse(provider, event, payloadOf(r, body))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	apps, _ := s.Store.Apps()
	results := []string{}
	for _, a := range apps {
		if a.SourceID != src.ID {
			continue
		}
		if !webhook.SameRepo(a.RepoURL, push.CloneURL) && !webhook.SameRepo(a.RepoURL, push.SSHURL) && !webhook.SameRepo(a.RepoURL, push.HTMLURL) {
			continue
		}
		_, msg := s.handlePush(a, push)
		results = append(results, msg)
	}
	if len(results) == 0 {
		writeJSON(w, 202, map[string]string{"message": "no app tracks " + push.FullName})
		return
	}
	writeJSON(w, 200, map[string]any{"results": results})
}
