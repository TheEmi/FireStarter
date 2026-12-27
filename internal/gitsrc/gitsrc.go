// Package gitsrc handles repository access: SSH deploy keys, GitHub App
// installation tokens and Forgejo/Gitea access tokens.
package gitsrc

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"firestarter/internal/store"
)

// GenerateDeployKey returns an ed25519 key pair (authorized_keys line, OpenSSH PEM).
func GenerateDeployKey(comment string) (pub, priv string, err error) {
	pk, sk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pk)
	if err != nil {
		return "", "", err
	}
	block, err := ssh.MarshalPrivateKey(sk, comment)
	if err != nil {
		return "", "", err
	}
	pub = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " " + comment
	return pub, string(pem.EncodeToMemory(block)), nil
}

// ---- GitHub App ----

func parseRSAKey(pemData string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return nil, errors.New("private key is not PEM encoded")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("GitHub App key must be RSA")
	}
	return rk, nil
}

// AppJWT creates the short-lived JWT a GitHub App uses to authenticate as itself.
func AppJWT(appID, privateKey string) (string, error) {
	key, err := parseRSAKey(privateKey)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	now := time.Now()
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": appID,
	})
	signing := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

func apiURL(src store.Source) string {
	if src.APIURL != "" {
		return strings.TrimRight(src.APIURL, "/")
	}
	return "https://api.github.com"
}

func ghRequest(ctx context.Context, method, u, auth string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", auth)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("github %s %s: %s: %s", method, u, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

type tokenCacheEntry struct {
	token   string
	expires time.Time
}

var (
	tokenMu    sync.Mutex
	tokenCache = map[string]tokenCacheEntry{}
)

// InstallationToken returns a (cached) installation access token.
func InstallationToken(ctx context.Context, src store.Source, installationID int64) (string, error) {
	key := fmt.Sprintf("%s/%d", src.ID, installationID)
	tokenMu.Lock()
	if e, ok := tokenCache[key]; ok && time.Until(e.expires) > 5*time.Minute {
		tokenMu.Unlock()
		return e.token, nil
	}
	tokenMu.Unlock()
	jwt, err := AppJWT(src.AppID, src.PrivateKey)
	if err != nil {
		return "", err
	}
	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	u := fmt.Sprintf("%s/app/installations/%d/access_tokens", apiURL(src), installationID)
	if err := ghRequest(ctx, http.MethodPost, u, "Bearer "+jwt, &res); err != nil {
		return "", err
	}
	tokenMu.Lock()
	tokenCache[key] = tokenCacheEntry{res.Token, res.ExpiresAt}
	tokenMu.Unlock()
	return res.Token, nil
}

// RepoInstallation finds the installation of the app that covers owner/repo.
func RepoInstallation(ctx context.Context, src store.Source, fullName string) (int64, error) {
	jwt, err := AppJWT(src.AppID, src.PrivateKey)
	if err != nil {
		return 0, err
	}
	var res struct {
		ID int64 `json:"id"`
	}
	if err := ghRequest(ctx, http.MethodGet, apiURL(src)+"/repos/"+fullName+"/installation", "Bearer "+jwt, &res); err != nil {
		return 0, err
	}
	return res.ID, nil
}

// AppInfo verifies GitHub App credentials and returns the app slug.
func AppInfo(ctx context.Context, src store.Source) (string, error) {
	jwt, err := AppJWT(src.AppID, src.PrivateKey)
	if err != nil {
		return "", err
	}
	var res struct {
		Slug string `json:"slug"`
	}
	if err := ghRequest(ctx, http.MethodGet, apiURL(src)+"/app", "Bearer "+jwt, &res); err != nil {
		return "", err
	}
	return res.Slug, nil
}

// RepoFullName extracts "owner/repo" from an HTTPS or SSH git URL.
func RepoFullName(repoURL string) string {
	s := strings.TrimSuffix(strings.TrimSpace(repoURL), ".git")
	if i := strings.Index(s, "://"); i >= 0 {
		if u, err := url.Parse(s); err == nil {
			return strings.Trim(u.Path, "/")
		}
	}
	if i := strings.Index(s, ":"); i >= 0 { // git@host:owner/repo
		return strings.Trim(s[i+1:], "/")
	}
	return s
}

// HTTPSURL converts an SSH remote to HTTPS where possible.
func HTTPSURL(repoURL string) string {
	s := strings.TrimSpace(repoURL)
	if strings.HasPrefix(s, "git@") {
		s = strings.TrimPrefix(s, "git@")
		s = "https://" + strings.Replace(s, ":", "/", 1)
	}
	if strings.HasPrefix(s, "ssh://") {
		if u, err := url.Parse(s); err == nil {
			return "https://" + u.Hostname() + u.Path
		}
	}
	return s
}

// SSHURL converts an HTTPS remote to the scp-style SSH form.
func SSHURL(repoURL string) string {
	s := strings.TrimSpace(repoURL)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil {
			p := strings.Trim(u.Path, "/")
			if !strings.HasSuffix(p, ".git") {
				p += ".git"
			}
			return "git@" + u.Hostname() + ":" + p
		}
	}
	return s
}

// CloneOptions describes how to fetch a repo.
type CloneOptions struct {
	App     store.App
	Source  *store.Source
	Commit  string
	Dest    string
	DataDir string
	Log     io.Writer
}

// Clone fetches the app's repository into Dest and returns the checked-out commit and its subject.
func Clone(ctx context.Context, o CloneOptions) (commit, subject string, err error) {
	repo := o.App.RepoURL
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	switch {
	case o.App.UseDeployKey && o.App.DeployKeyPriv != "":
		keyPath := filepath.Join(o.DataDir, "keys", o.App.ID)
		os.MkdirAll(filepath.Dir(keyPath), 0o700)
		if err := os.WriteFile(keyPath, []byte(o.App.DeployKeyPriv), 0o600); err != nil {
			return "", "", err
		}
		known := filepath.Join(o.DataDir, "keys", "known_hosts")
		repo = SSHURL(repo)
		env = append(env, fmt.Sprintf("GIT_SSH_COMMAND=ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=%s", keyPath, known))
		fmt.Fprintf(o.Log, "using deploy key for %s\n", repo)
	case o.Source != nil && o.Source.Kind == store.SourceGitHubApp:
		full := RepoFullName(repo)
		inst, err := RepoInstallation(ctx, *o.Source, full)
		if err != nil {
			return "", "", fmt.Errorf("GitHub App is not installed on %s: %w", full, err)
		}
		tok, err := InstallationToken(ctx, *o.Source, inst)
		if err != nil {
			return "", "", err
		}
		repo = withUserInfo(HTTPSURL(repo), "x-access-token", tok)
		fmt.Fprintf(o.Log, "using GitHub App %q installation %d\n", o.Source.Name, inst)
	case o.Source != nil && o.Source.Token != "":
		repo = withUserInfo(HTTPSURL(repo), "oauth2", o.Source.Token)
		fmt.Fprintf(o.Log, "using access token from source %q\n", o.Source.Name)
	}

	git := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, redact(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}

	os.RemoveAll(o.Dest)
	branch := o.App.Branch
	if branch == "" {
		branch = "main"
	}
	fmt.Fprintf(o.Log, "$ git clone --branch %s %s\n", branch, redact(repo))
	// "--" keeps a repository URL that starts with "-" from being read as an option.
	if _, err := git("", "clone", "--depth", "50", "--recurse-submodules", "--shallow-submodules", "--branch", branch, "--", repo, o.Dest); err != nil {
		return "", "", err
	}
	if o.Commit != "" && !commitRe.MatchString(o.Commit) {
		return "", "", fmt.Errorf("%q is not a commit id", o.Commit)
	}
	if o.Commit != "" {
		if _, err := git(o.Dest, "checkout", "--quiet", o.Commit, "--"); err != nil {
			fmt.Fprintf(o.Log, "warning: commit %s not found in shallow clone, using branch head\n", o.Commit)
		}
	}
	commit, _ = git(o.Dest, "rev-parse", "HEAD")
	subject, _ = git(o.Dest, "log", "-1", "--format=%s")
	fmt.Fprintf(o.Log, "checked out %s: %s\n", commit, subject)
	return commit, subject, nil
}

func withUserInfo(raw, user, pass string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = url.UserPassword(user, pass)
	return u.String()
}

// redact removes credentials embedded in URLs from log output.
func redact(s string) string {
	for {
		i := strings.Index(s, "://")
		if i < 0 {
			return s
		}
		rest := s[i+3:]
		at := strings.Index(rest, "@")
		slash := strings.IndexAny(rest, "/ \n")
		if at < 0 || (slash >= 0 && slash < at) {
			return s[:i+3] + redact(rest)
		}
		return s[:i+3] + "***@" + redact(rest[at+1:])
	}
}

// ---- repository listing & GitHub App manifest flow ----

type Repo struct {
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	SSHURL        string `json:"ssh_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
}

// ListRepos returns repositories accessible through the source.
func ListRepos(ctx context.Context, src store.Source) ([]Repo, error) {
	switch src.Kind {
	case store.SourceGitHubApp:
		jwt, err := AppJWT(src.AppID, src.PrivateKey)
		if err != nil {
			return nil, err
		}
		var insts []struct {
			ID int64 `json:"id"`
		}
		if err := ghRequest(ctx, http.MethodGet, apiURL(src)+"/app/installations?per_page=100", "Bearer "+jwt, &insts); err != nil {
			return nil, err
		}
		out := []Repo{}
		for _, in := range insts {
			tok, err := InstallationToken(ctx, src, in.ID)
			if err != nil {
				return nil, err
			}
			for page := 1; page <= 10; page++ {
				var res struct {
					Repositories []Repo `json:"repositories"`
				}
				u := fmt.Sprintf("%s/installation/repositories?per_page=100&page=%d", apiURL(src), page)
				if err := ghRequest(ctx, http.MethodGet, u, "token "+tok, &res); err != nil {
					return nil, err
				}
				out = append(out, res.Repositories...)
				if len(res.Repositories) < 100 {
					break
				}
			}
		}
		return out, nil
	case store.SourceForgejo:
		if src.Token == "" {
			return nil, errors.New("this source has no access token")
		}
		out := []Repo{}
		base := strings.TrimRight(src.APIURL, "/")
		if base == "" {
			base = strings.TrimRight(src.BaseURL, "/") + "/api/v1"
		}
		for page := 1; page <= 10; page++ {
			var res []Repo
			if err := ghRequest(ctx, http.MethodGet, fmt.Sprintf("%s/user/repos?limit=50&page=%d", base, page), "token "+src.Token, &res); err != nil {
				return nil, err
			}
			out = append(out, res...)
			if len(res) < 50 {
				break
			}
		}
		return out, nil
	}
	return nil, errors.New("listing repositories is supported for GitHub Apps and Forgejo sources with a token")
}

// ManifestConversion completes the GitHub App manifest flow.
type AppCredentials struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	PEM           string `json:"pem"`
	WebhookSecret string `json:"webhook_secret"`
	HTMLURL       string `json:"html_url"`
}

func ManifestConversion(ctx context.Context, api, code string) (AppCredentials, error) {
	var res AppCredentials
	u := strings.TrimRight(api, "/") + "/app-manifests/" + url.PathEscape(code) + "/conversions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return res, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return res, fmt.Errorf("github manifest conversion: %s: %s", resp.Status, body)
	}
	return res, json.Unmarshal(body, &res)
}

// commitRe accepts a full or abbreviated hex commit id (from a webhook or the API).
var commitRe = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)
