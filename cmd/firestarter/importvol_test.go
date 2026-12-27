package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func writeZip(t *testing.T, entries map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "server.zip")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	f.Close()
	return p
}

func TestUnzipWindowsFolder(t *testing.T) {
	// "Send to → Compressed (zipped) folder" on Windows: one top folder.
	z := writeZip(t, map[string]string{
		"ATM9 Server/server.properties":        "level-name=world\n",
		`ATM9 Server\mods\jei.jar`:             "jar",
		"ATM9 Server/world/region/r.0.0.mca":   "region",
		"ATM9 Server/config/forge-common.toml": "x",
	})
	dir := t.TempDir()
	got, err := unzip(z, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(dir, "ATM9 Server") {
		t.Fatalf("import folder %s, want the single top folder", got)
	}
	for _, f := range []string{"server.properties", "mods/jei.jar", "world/region/r.0.0.mca", "config/forge-common.toml"} {
		if _, err := os.Stat(filepath.Join(got, f)); err != nil {
			t.Errorf("missing %s", f)
		}
	}
}

func TestUnzipRefusesEscapes(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "evil")
	for _, name := range []string{"../evil", "a/../../evil", "/etc/evil", `..\evil`} {
		z := writeZip(t, map[string]string{name: "x"})
		dir := t.TempDir()
		if _, err := unzip(z, filepath.Join(dir)); err == nil {
			t.Errorf("unpacked %q", name)
		}
		if _, err := os.Stat(outside); err == nil {
			t.Fatalf("%q escaped the folder", name)
		}
	}
}
