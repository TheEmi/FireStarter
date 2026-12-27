// Package webhook verifies and parses push webhooks from GitHub (repository
// webhooks and GitHub Apps) and Forgejo/Gitea.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type Provider string

const (
	GitHub  Provider = "github"
	Forgejo Provider = "forgejo"
)

type Push struct {
	Provider       Provider
	Event          string
	Branch         string
	Commit         string
	Message        string
	FullName       string
	CloneURL       string
	SSHURL         string
	HTMLURL        string
	InstallationID int64
	Deleted        bool
}

var ErrSignature = errors.New("invalid webhook signature")

// Detect reports which forge sent the request and the event name.
func Detect(h http.Header) (Provider, string) {
	switch {
	case h.Get("X-Forgejo-Event") != "":
		return Forgejo, h.Get("X-Forgejo-Event")
	case h.Get("X-Gitea-Event") != "":
		return Forgejo, h.Get("X-Gitea-Event")
	case h.Get("X-GitHub-Event") != "":
		return GitHub, h.Get("X-GitHub-Event")
	}
	return "", ""
}

// Verify checks the HMAC-SHA256 signature of body against secret.
// GitHub sends "sha256=<hex>" in X-Hub-Signature-256; Forgejo/Gitea send bare
// hex in X-Forgejo-Signature / X-Gitea-Signature (and also X-Hub-Signature-256).
func Verify(h http.Header, body []byte, secret string) error {
	if secret == "" {
		return errors.New("no webhook secret configured")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, name := range []string{"X-Hub-Signature-256", "X-Forgejo-Signature", "X-Gitea-Signature"} {
		v := strings.TrimPrefix(h.Get(name), "sha256=")
		if v == "" {
			continue
		}
		got, err := hex.DecodeString(v)
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
		return ErrSignature
	}
	return ErrSignature
}

// Parse decodes a push event payload. The GitHub and Forgejo formats share the
// fields used here.
func Parse(p Provider, event string, body []byte) (Push, error) {
	var raw struct {
		Ref        string `json:"ref"`
		After      string `json:"after"`
		Deleted    bool   `json:"deleted"`
		HeadCommit *struct {
			ID      string `json:"id"`
			Message string `json:"message"`
		} `json:"head_commit"`
		Commits []struct {
			ID      string `json:"id"`
			Message string `json:"message"`
		} `json:"commits"`
		Repository struct {
			FullName string `json:"full_name"`
			CloneURL string `json:"clone_url"`
			SSHURL   string `json:"ssh_url"`
			HTMLURL  string `json:"html_url"`
		} `json:"repository"`
		Installation *struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Push{}, err
	}
	push := Push{
		Provider: p, Event: event, Commit: raw.After, Deleted: raw.Deleted,
		FullName: raw.Repository.FullName, CloneURL: raw.Repository.CloneURL,
		SSHURL: raw.Repository.SSHURL, HTMLURL: raw.Repository.HTMLURL,
	}
	if strings.HasPrefix(raw.Ref, "refs/heads/") {
		push.Branch = strings.TrimPrefix(raw.Ref, "refs/heads/")
	}
	if raw.HeadCommit != nil {
		push.Message = raw.HeadCommit.Message
	} else if n := len(raw.Commits); n > 0 {
		push.Message = raw.Commits[n-1].Message
	}
	if i := strings.IndexByte(push.Message, '\n'); i >= 0 {
		push.Message = push.Message[:i]
	}
	if raw.Installation != nil {
		push.InstallationID = raw.Installation.ID
	}
	return push, nil
}

// SameRepo compares a repository URL from config with one from a webhook,
// ignoring scheme, credentials, ".git" suffix and case.
func SameRepo(a, b string) bool {
	return normalize(a) == normalize(b) && normalize(a) != ""
}

func normalize(u string) string {
	s := strings.ToLower(strings.TrimSpace(u))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	for _, p := range []string{"https://", "http://", "ssh://", "git://"} {
		s = strings.TrimPrefix(s, p)
	}
	if i := strings.IndexByte(s, '@'); i >= 0 && i < strings.IndexByte(s+"/", '/') {
		s = s[i+1:]
	}
	s = strings.Replace(s, ":", "/", 1) // git@host:owner/repo -> host/owner/repo
	// Drop an explicit ssh port ("host/22/owner") left by the replace above.
	parts := strings.Split(s, "/")
	if len(parts) > 3 {
		if isDigits(parts[1]) {
			parts = append(parts[:1], parts[2:]...)
		}
	}
	return strings.Join(parts, "/")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
