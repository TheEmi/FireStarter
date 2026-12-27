package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
)

func sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func TestVerify(t *testing.T) {
	body := []byte(`{"ref":"refs/heads/main"}`)
	gh := http.Header{}
	gh.Set("X-GitHub-Event", "push")
	gh.Set("X-Hub-Signature-256", "sha256="+sign("s3cret", body))
	if err := Verify(gh, body, "s3cret"); err != nil {
		t.Fatalf("github: %v", err)
	}
	if err := Verify(gh, body, "wrong"); err == nil {
		t.Fatal("github: wrong secret accepted")
	}
	fj := http.Header{}
	fj.Set("X-Forgejo-Event", "push")
	fj.Set("X-Forgejo-Signature", sign("s3cret", body))
	if err := Verify(fj, body, "s3cret"); err != nil {
		t.Fatalf("forgejo: %v", err)
	}
	if err := Verify(http.Header{}, body, "s3cret"); err == nil {
		t.Fatal("unsigned request accepted")
	}
	if err := Verify(gh, body, ""); err == nil {
		t.Fatal("empty secret accepted")
	}
	if p, e := Detect(fj); p != Forgejo || e != "push" {
		t.Fatalf("detect: %s %s", p, e)
	}
}

func TestParse(t *testing.T) {
	body := []byte(`{"ref":"refs/heads/dev","after":"abc123","head_commit":{"id":"abc123","message":"fix: thing\n\nlong body"},
	"repository":{"full_name":"o/r","clone_url":"https://github.com/o/r.git","ssh_url":"git@github.com:o/r.git"},"installation":{"id":42}}`)
	p, err := Parse(GitHub, "push", body)
	if err != nil {
		t.Fatal(err)
	}
	if p.Branch != "dev" || p.Commit != "abc123" || p.Message != "fix: thing" || p.InstallationID != 42 {
		t.Fatalf("unexpected %+v", p)
	}
}

func TestSameRepo(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://github.com/Owner/Repo", "https://github.com/owner/repo.git", true},
		{"git@github.com:owner/repo.git", "https://github.com/owner/repo", true},
		{"https://x-access-token:abc@github.com/owner/repo", "https://github.com/owner/repo.git", true},
		{"ssh://git@codeberg.org:22/owner/repo.git", "https://codeberg.org/owner/repo", true},
		{"https://github.com/owner/repo", "https://github.com/owner/other", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := SameRepo(c.a, c.b); got != c.want {
			t.Errorf("SameRepo(%q,%q)=%v", c.a, c.b, got)
		}
	}
}
