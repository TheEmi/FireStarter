package update

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// setup makes an upstream repository and the checkout FireStarter was
// installed from, whose deploy/install.sh records how it was called.
func setup(t *testing.T, installScript string) (upstream, src string, cfg Config, data string) {
	root := t.TempDir()
	upstream = filepath.Join(root, "upstream")
	os.MkdirAll(filepath.Join(upstream, "deploy"), 0o755)
	run(t, upstream, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(upstream, "deploy", "install.sh"), []byte(installScript), 0o755)
	run(t, upstream, "git", "add", ".")
	run(t, upstream, "git", "commit", "-q", "-m", "first")
	src = filepath.Join(root, "src")
	run(t, root, "git", "clone", "-q", upstream, src)
	data = filepath.Join(root, "data")
	os.MkdirAll(data, 0o700)
	conf := filepath.Join(root, "install.conf")
	os.WriteFile(conf, []byte("# test\nSOURCE_DIR='"+src+"'\nDATA_DIR='"+data+"'\nLISTEN=':8080'\nDOMAIN=''\n"), 0o644)
	t.Setenv("FIRESTARTER_INSTALL_CONF", conf)
	ConfPath = conf
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SourceDir != src || cfg.DataDir != data || cfg.Listen != ":8080" {
		t.Fatalf("config: %+v", cfg)
	}
	return
}

func commit(t *testing.T, repo, file, msg string) {
	os.WriteFile(filepath.Join(repo, file), []byte(msg), 0o644)
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-q", "-m", msg)
}

func TestCheckAndRun(t *testing.T) {
	upstream, src, cfg, data := setup(t, "#!/bin/sh\necho \"install.sh $* from $(pwd) at $(git -c safe.directory='*' rev-parse --short HEAD)\"\n")
	ctx := context.Background()
	s, err := Check(ctx, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if s.Upstream != "origin/main" || s.Behind != 0 || s.Dirty {
		t.Fatalf("fresh checkout: %+v", s)
	}
	commit(t, upstream, "a.txt", "fix the thing")
	commit(t, upstream, "b.txt", "add a feature")
	s, err = Check(ctx, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if s.Behind != 2 || len(s.Commits) != 2 || s.Commits[0].Subject != "add a feature" {
		t.Fatalf("after two upstream commits: %+v", s)
	}

	var out bytes.Buffer
	if err := Run(ctx, cfg, data, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	head := run(t, src, "git", "rev-parse", "HEAD")
	if head != run(t, upstream, "git", "rev-parse", "HEAD") {
		t.Fatal("checkout was not fast-forwarded")
	}
	if !strings.Contains(out.String(), "pulling 2 commit(s)") || !strings.Contains(out.String(), "install.sh --update from "+src+" at "+head[:7]) {
		t.Fatalf("output:\n%s", out.String())
	}
	st, ok := ReadState(data)
	if !ok || !st.OK || st.To != head || st.FinishedAt == nil || st.From == head {
		t.Fatalf("state: %+v", st)
	}
	if InProgress(data) {
		t.Fatal("lock still held")
	}
}

func TestRunFailures(t *testing.T) {
	upstream, src, cfg, data := setup(t, "#!/bin/sh\necho building; exit 3\n")
	ctx := context.Background()
	var out bytes.Buffer
	if err := Run(ctx, cfg, data, &out); err == nil {
		t.Fatal("a failing install.sh reported success")
	}
	if st, _ := ReadState(data); st.OK || !strings.Contains(st.Error, "install.sh --update") {
		t.Fatalf("state after failure: %+v", st)
	}

	// Diverged: a local commit and a different upstream commit.
	commit(t, upstream, "x.txt", "upstream change")
	commit(t, src, "y.txt", "local change")
	out.Reset()
	err := Run(ctx, cfg, data, &out)
	if err == nil || !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("diverged checkout: %v\n%s", err, out.String())
	}

	// A second update while one holds the lock.
	lock, _ := os.OpenFile(lockPath(data), os.O_RDWR|os.O_CREATE, 0o600)
	defer lock.Close()
	if err := flock(lock); err != nil {
		t.Fatal(err)
	}
	if !InProgress(data) {
		t.Fatal("InProgress missed a held lock")
	}
	if err := Run(ctx, cfg, data, &out); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("concurrent update: %v", err)
	}
}

// Hooks in the checkout (which may belong to another user) never run.
func TestHooksDoNotRun(t *testing.T) {
	upstream, src, cfg, data := setup(t, "#!/bin/sh\nexit 0\n")
	canary := filepath.Join(t.TempDir(), "hook-ran")
	hook := filepath.Join(src, ".git", "hooks", "post-merge")
	os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+canary+"\n"), 0o755)
	commit(t, upstream, "z.txt", "new")
	var out bytes.Buffer
	if err := Run(context.Background(), cfg, data, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(canary); err == nil {
		t.Fatal("a git hook of the checkout ran during the update")
	}
}

func TestMissingConfig(t *testing.T) {
	ConfPath = filepath.Join(t.TempDir(), "nope.conf")
	t.Setenv("FIRESTARTER_INSTALL_CONF", ConfPath)
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "install.sh") {
		t.Fatalf("missing config: %v", err)
	}
}
