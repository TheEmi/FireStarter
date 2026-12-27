package gitsrc

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
)

func TestURLs(t *testing.T) {
	if got := RepoFullName("https://github.com/o/r.git"); got != "o/r" {
		t.Error(got)
	}
	if got := RepoFullName("git@github.com:o/r.git"); got != "o/r" {
		t.Error(got)
	}
	if got := SSHURL("https://codeberg.org/o/r"); got != "git@codeberg.org:o/r.git" {
		t.Error(got)
	}
	if got := HTTPSURL("git@github.com:o/r.git"); got != "https://github.com/o/r.git" {
		t.Error(got)
	}
	if got := redact("fatal: https://x-access-token:SECRET@github.com/o/r failed"); strings.Contains(got, "SECRET") {
		t.Error(got)
	}
}

func TestAppJWT(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	jwt, err := AppJWT("12345", pemKey)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatal(jwt)
	}
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if !strings.Contains(string(claims), `"iss":"12345"`) {
		t.Fatal(string(claims))
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatal(err)
	}
}

func TestDeployKey(t *testing.T) {
	pub, priv, err := GenerateDeployKey("firestarter-test")
	if err != nil || !strings.HasPrefix(pub, "ssh-ed25519 ") || !strings.Contains(priv, "OPENSSH PRIVATE KEY") {
		t.Fatalf("%v %q", err, pub)
	}
}
