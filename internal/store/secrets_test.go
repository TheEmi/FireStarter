package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealUnseal(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	v, err := st.Seal("hunter2")
	if err != nil || !Sealed(v) || strings.Contains(v, "hunter2") {
		t.Fatalf("seal: %q %v", v, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "secret.key")); err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != 32 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	if p, err := st.Unseal(v); err != nil || p != "hunter2" {
		t.Fatalf("unseal: %q %v", p, err)
	}
	if p, _ := st.Unseal("plain"); p != "plain" {
		t.Fatal("unsealed values must pass through")
	}
	// A second store on the same directory reads the same key.
	st2, _ := Open(filepath.Join(dir, "x.db"))
	defer st2.Close()
	if p, err := st2.Unseal(v); err != nil || p != "hunter2" {
		t.Fatalf("reopen: %q %v", p, err)
	}
	env, err := st.AppEnv(App{Runtime: RuntimeConfig{Env: map[string]string{"A": "1", "B": "plain"}, Secrets: map[string]string{"B": v}}})
	if err != nil || env["A"] != "1" || env["B"] != "hunter2" {
		t.Fatalf("env: %v %v", env, err)
	}
	// Tampering is detected.
	if _, err := st.Unseal(v[:len(v)-2] + "AA"); err == nil {
		t.Fatal("tampered value decrypted")
	}
	// A different key cannot decrypt.
	other := t.TempDir()
	st3, _ := Open(filepath.Join(other, "x.db"))
	defer st3.Close()
	if _, err := st3.Unseal(v); err == nil {
		t.Fatal("decrypted with another key")
	}
}
