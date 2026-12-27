package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The init must stay PID 1 and stop the app cleanly: a stop is Ctrl+Alt+Del,
// which the kernel turns into SIGINT for init only with ctrl-alt-del=0.
func TestInitSupervisesTheApp(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	os.Symlink("/bin/sh", filepath.Join(root, "bin", "sh"))
	for _, ic := range []imageConfig{
		{Entrypoint: []string{"/start"}, Cmd: []string{"--nogui"}},
		{Entrypoint: []string{"/start"}, User: "minecraft"},
		{},
	} {
		if err := writeInit(root, ic, false); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(filepath.Join(root, "firestarter-init"))
		script := string(raw)
		for _, want := range []string{
			"echo 0 2>/dev/null >/proc/sys/kernel/ctrl-alt-del",
			"trap fs_stop INT TERM",
			"kill -TERM \"$fs_app\"",
			"fs_app=$!",
			"sync\n",
			"echo b 2>/dev/null >/proc/sysrq-trigger",
		} {
			if !strings.Contains(script, want) {
				t.Errorf("init for %+v lacks %q", ic, want)
			}
		}
		for _, line := range strings.Split(script, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "exec ") {
				t.Errorf("init for %+v execs the app (%q): it would be PID 1 and never get a clean stop", ic, line)
			}
		}
		if ic.User != "" && !strings.Contains(script, `su -s /bin/sh 'minecraft' -c 'exec '\''/start'\''' 0<&0 &`) {
			t.Errorf("non-root image user not honoured:\n%s", script)
		}
	}
}

// The shell sets a default PATH before init runs, so the image's PATH (where
// e.g. Java lives) must not be skipped as "already set by the runtime".
func TestInitUsesImagePath(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	os.Symlink("/bin/sh", filepath.Join(root, "bin", "sh"))
	ic := imageConfig{Entrypoint: []string{"/start"}, Env: []string{"PATH=/opt/java/openjdk/bin:/usr/bin:/bin", "JAVA_HOME=/opt/java/openjdk"}}
	if err := writeInit(root, ic, false); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "firestarter-init"))
	script := string(raw)
	envDrive := strings.Index(script, `. "/dev/$FIRESTARTER_ENV"`)
	before := strings.Index(script, `fs_shell_path="$PATH"`)
	set := strings.Index(script, `[ "$PATH" = "$fs_shell_path" ] && PATH='/opt/java/openjdk/bin:/usr/bin:/bin'`)
	if before < 0 || envDrive < 0 || set < 0 || !(before < envDrive && envDrive < set) {
		t.Fatalf("image PATH not applied after the env drive:\n%s", script)
	}
	if strings.Contains(script, `${PATH+x}`) {
		t.Error("PATH is still guarded by the generic already-set check")
	}
}
