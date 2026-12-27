package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"firestarter/internal/store"
)

func TestEnvScriptRoundTrip(t *testing.T) {
	dir := t.TempDir()
	canary := filepath.Join(dir, "canary") // created only if a value were executed
	env := map[string]string{
		"PLAIN":  "hello",
		"QUOTES": `it's "quoted"`,
		"SHELLY": "$(touch " + canary + ") `touch " + canary + "` $HOME ${X:-y} ; true &",
		"MULTI":  "line1\nline2\n",
		"EMPTY":  "",
	}
	data, err := envScript(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(data)%4096 != 0 {
		t.Fatalf("size %d is not a multiple of 4096", len(data))
	}
	p := filepath.Join(dir, "env.drive")
	os.WriteFile(p, data, 0o600)
	tried := 0
	for _, sh := range []string{"sh", "bash", "dash", "busybox"} {
		bin, err := exec.LookPath(sh)
		if err != nil {
			continue
		}
		tried++
		args := []string{"-c", `. "$1"; for k in PLAIN QUOTES SHELLY MULTI EMPTY; do eval "printf '%s\0' \"\$$k\""; done`, "x", p}
		if sh == "busybox" {
			args = append([]string{"sh"}, args...)
		}
		out, err := exec.Command(bin, args...).Output()
		if err != nil {
			t.Fatalf("%s: %v", sh, err)
		}
		got := strings.Split(string(out), "\x00")
		for i, k := range []string{"PLAIN", "QUOTES", "SHELLY", "MULTI", "EMPTY"} {
			if got[i] != env[k] {
				t.Errorf("%s: %s = %q, want %q", sh, k, got[i], env[k])
			}
		}
	}
	t.Logf("checked with %d shells", tried)
	if _, err := os.Stat(canary); err == nil {
		t.Fatal("a value was executed")
	}
	if _, err := envScript(map[string]string{"BAD-NAME": "x"}); err == nil {
		t.Fatal("invalid names must be rejected")
	}
}

func TestEnvDriveBootArgsAndSpec(t *testing.T) {
	m := testManager(t)
	sealed, _ := m.Store.Seal("s3cret")
	app := store.App{ID: "e1", Name: "envy", Kind: store.KindMicroVM,
		Runtime: store.RuntimeConfig{VCPUs: 1, MemoryMB: 128, Env: map[string]string{"A": "1"}, Secrets: map[string]string{"TOKEN": sealed}},
		Net:     store.NetConfig{IP: "10.88.0.2"}, Volumes: []store.Volume{{ID: "v1", Name: "data", SizeMB: 8, MountPath: "/data"}}}
	d := mkDep(t, m, app.ID, 1, store.DepRunning)

	// Old deployments: env (and secrets) on the command line, as before.
	spec, err := m.specFor(app, d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(spec.BootArgs, `TOKEN="s3cret"`) || spec.ConfigHash != "" {
		t.Fatalf("legacy boot args: %s", spec.BootArgs)
	}

	// New deployments: a read-only env drive after the volumes.
	d.EnvDrive = true
	spec, err = m.specFor(app, d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(spec.BootArgs, "s3cret") || strings.Contains(spec.BootArgs, "A=") || !strings.Contains(spec.BootArgs, "FIRESTARTER_ENV=vdc") {
		t.Fatalf("boot args leak env or miss the drive: %s", spec.BootArgs)
	}
	last := spec.Volumes[len(spec.Volumes)-1]
	if last.ID != "env" || !last.ReadOnly || spec.ConfigHash == "" {
		t.Fatalf("env drive: %+v hash %q", last, spec.ConfigHash)
	}
	raw, _ := os.ReadFile(last.Path)
	if !strings.Contains(string(raw), "export TOKEN='s3cret'") {
		t.Fatalf("drive content: %q", raw)
	}
	if fi, _ := os.Stat(last.Path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("drive mode %v", fi.Mode())
	}
	// Changing a secret changes the snapshot hash (no resume into old env).
	h1 := m.specHash(spec)
	sealed2, _ := m.Store.Seal("other")
	app.Runtime.Secrets["TOKEN"] = sealed2
	spec2, _ := m.specFor(app, d)
	if m.specHash(spec2) == h1 {
		t.Fatal("secret change did not change the spec hash")
	}
	// Display masks secrets.
	shown, _ := BootArgs(MaskSecrets(app), store.Deployment{}, m.Store.Settings().Network)
	if strings.Contains(shown, "other") || !strings.Contains(shown, `TOKEN="<secret>"`) {
		t.Fatalf("masked: %s", shown)
	}
}
