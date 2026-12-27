// Package update upgrades an installed FireStarter from the git checkout that
// deploy/install.sh was run from (recorded in /etc/firestarter/install.conf):
// fast-forward the checkout to its upstream branch, then run
// `deploy/install.sh --update`, which rebuilds, installs and restarts.
//
// The update runs outside the service (a transient systemd unit when started
// from the dashboard), because installing restarts the service.
package update

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ConfPath is where install.sh records how FireStarter was installed.
var ConfPath = envOr("FIRESTARTER_INSTALL_CONF", "/etc/firestarter/install.conf")

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// Config is install.conf: KEY='value' lines written by install.sh.
type Config struct {
	SourceDir string
	DataDir   string
	BinDir    string
	Listen    string
	Domain    string
}

// LoadConfig reads install.conf. It must belong to root and not be writable by
// others: it decides what the update builds and runs as root.
func LoadConfig() (Config, error) {
	var c Config
	f, err := os.Open(ConfPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return c, fmt.Errorf("%s not found: FireStarter was not installed with deploy/install.sh, or with a version before updates existed (run install.sh once more)", ConfPath)
		}
		return c, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return c, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Getenv("FIRESTARTER_INSTALL_CONF") == "" && (st.Uid != 0 || fi.Mode().Perm()&0o022 != 0) {
		return c, fmt.Errorf("%s must belong to root and not be writable by others", ConfPath)
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		v = strings.TrimSuffix(strings.TrimPrefix(v, "'"), "'")
		switch k {
		case "SOURCE_DIR":
			c.SourceDir = v
		case "DATA_DIR":
			c.DataDir = v
		case "BIN_DIR":
			c.BinDir = v
		case "LISTEN":
			c.Listen = v
		case "DOMAIN":
			c.Domain = v
		}
	}
	if err := sc.Err(); err != nil {
		return c, err
	}
	if c.SourceDir == "" || !filepath.IsAbs(c.SourceDir) {
		return c, fmt.Errorf("%s has no SOURCE_DIR", ConfPath)
	}
	if _, err := os.Stat(filepath.Join(c.SourceDir, "deploy", "install.sh")); err != nil {
		return c, fmt.Errorf("the recorded checkout %s has no deploy/install.sh", c.SourceDir)
	}
	return c, nil
}

// git runs git in the checkout. The checkout may belong to another user (the
// one who ran install.sh from it), which git refuses by default; their hooks
// never run as root.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-c", "safe.directory=" + dir, "-c", "core.hooksPath=/dev/null", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

type Commit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
	Date    string `json:"date"`
}

// Status describes the checkout and what an update would install.
type Status struct {
	SourceDir string    `json:"source_dir"`
	Branch    string    `json:"branch"`
	Upstream  string    `json:"upstream"`          // "" = no upstream: an update rebuilds the checkout as it is
	Head      string    `json:"head"`              // checkout HEAD (full hash)
	Behind    int       `json:"behind"`            // commits on the upstream not in HEAD
	Ahead     int       `json:"ahead"`             // local commits not on the upstream
	Commits   []Commit  `json:"commits,omitempty"` // up to 30 of the Behind commits, newest first
	Dirty     bool      `json:"dirty"`             // uncommitted changes (they are built too)
	Owner     string    `json:"owner,omitempty"`   // set when the checkout does not belong to root
	FetchErr  string    `json:"fetch_error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Check inspects the checkout; with fetch it first fetches the upstream.
func Check(ctx context.Context, c Config, fetch bool) (Status, error) {
	s := Status{SourceDir: c.SourceDir, CheckedAt: time.Now()}
	dir := c.SourceDir
	if fi, err := os.Stat(dir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
			s.Owner = strconv.Itoa(int(st.Uid))
			if u, err := user.LookupId(s.Owner); err == nil {
				s.Owner = u.Username
			}
		}
	}
	var err error
	if s.Head, err = git(ctx, dir, "rev-parse", "HEAD"); err != nil {
		return s, err
	}
	s.Branch, _ = git(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if out, _ := git(ctx, dir, "status", "--porcelain", "--untracked-files=no"); out != "" {
		s.Dirty = true
	}
	s.Upstream, _ = git(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	if s.Upstream == "" {
		return s, nil
	}
	if fetch {
		fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		_, ferr := git(fctx, dir, "fetch", "--quiet", "--no-tags")
		cancel()
		if ferr != nil {
			s.FetchErr = ferr.Error()
		}
	}
	if out, err := git(ctx, dir, "rev-list", "--left-right", "--count", "HEAD...@{u}"); err == nil {
		if f := strings.Fields(out); len(f) == 2 {
			s.Ahead, _ = strconv.Atoi(f[0])
			s.Behind, _ = strconv.Atoi(f[1])
		}
	}
	if s.Behind > 0 {
		out, _ := git(ctx, dir, "log", "--format=%h%x09%cs%x09%s", "-n", "30", "HEAD..@{u}")
		for _, l := range strings.Split(out, "\n") {
			if p := strings.SplitN(l, "\t", 3); len(p) == 3 {
				s.Commits = append(s.Commits, Commit{Hash: p[0], Date: p[1], Subject: p[2]})
			}
		}
	}
	return s, nil
}

// ---------------- running an update ----------------

// State is the outcome of the last update, kept in the data directory.
type State struct {
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	OK         bool       `json:"ok"`
	Error      string     `json:"error,omitempty"`
	From       string     `json:"from,omitempty"` // commit before
	To         string     `json:"to,omitempty"`   // commit built
}

func statePath(dataDir string) string { return filepath.Join(dataDir, "update.json") }
func LogPath(dataDir string) string   { return filepath.Join(dataDir, "update.log") }
func lockPath(dataDir string) string  { return filepath.Join(dataDir, "update.lock") }

func ReadState(dataDir string) (State, bool) {
	var s State
	raw, err := os.ReadFile(statePath(dataDir))
	if err != nil || json.Unmarshal(raw, &s) != nil {
		return s, false
	}
	return s, true
}

func writeState(dataDir string, s State) {
	raw, _ := json.MarshalIndent(s, "", "  ")
	os.WriteFile(statePath(dataDir), raw, 0o600)
}

// InProgress reports whether an update holds the lock right now.
func InProgress(dataDir string) bool {
	f, err := os.OpenFile(lockPath(dataDir), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// Run performs the update, writing progress to out. Only one runs at a time.
func Run(ctx context.Context, c Config, dataDir string, out io.Writer) (err error) {
	lock, err := os.OpenFile(lockPath(dataDir), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another update is already running")
	}
	st := State{StartedAt: time.Now()}
	writeState(dataDir, st)
	defer func() {
		now := time.Now()
		st.FinishedAt, st.OK = &now, err == nil
		if err != nil {
			st.Error = err.Error()
			fmt.Fprintf(out, "\nupdate failed: %v\n", err)
		}
		writeState(dataDir, st)
	}()

	s, err := Check(ctx, c, true)
	if err != nil {
		return err
	}
	st.From = s.Head
	fmt.Fprintf(out, "checkout: %s (%s)\n", c.SourceDir, s.Branch)
	if s.Owner != "" {
		fmt.Fprintf(out, "note: the checkout belongs to %s, who decides what gets installed\n", s.Owner)
	}
	switch {
	case s.Upstream == "":
		fmt.Fprintln(out, "no upstream branch: rebuilding the checkout as it is")
	case s.FetchErr != "":
		return fmt.Errorf("fetch from %s: %s", s.Upstream, s.FetchErr)
	case s.Behind == 0:
		fmt.Fprintf(out, "%s has nothing new; rebuilding %s\n", s.Upstream, short(s.Head))
	default:
		fmt.Fprintf(out, "pulling %d commit(s) from %s\n", s.Behind, s.Upstream)
		if _, err := git(ctx, c.SourceDir, "merge", "--ff-only", "--quiet", "@{u}"); err != nil {
			return fmt.Errorf("%w (the checkout has diverged from %s or has conflicting local changes; fix it by hand)", err, s.Upstream)
		}
	}
	st.To, _ = git(ctx, c.SourceDir, "rev-parse", "HEAD")
	fmt.Fprintf(out, "installing %s\n\n", short(st.To))

	cmd := exec.CommandContext(ctx, "bash", filepath.Join(c.SourceDir, "deploy", "install.sh"), "--update")
	cmd.Dir = c.SourceDir
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("install.sh --update: %w", err)
	}
	return nil
}

// unitEnv passes what the update needs from the service's environment to the
// transient unit, which otherwise starts with systemd's bare one.
func unitEnv() []string {
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	out := []string{}
	for k, v := range map[string]string{"HOME": home, "PATH": os.Getenv("PATH"), "LANG": os.Getenv("LANG")} {
		if v != "" {
			out = append(out, "--setenv="+k+"="+v)
		}
	}
	return out
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// Start launches `firestarter update --yes` outside the service, so that the
// service restart at the end of the install does not kill it.
func Start(dataDir string) error {
	if InProgress(dataDir) {
		return errors.New("an update is already running")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{self, "-data", dataDir, "update", "--yes", "--log", LogPath(dataDir)}
	if sr, err := exec.LookPath("systemd-run"); err == nil && os.Geteuid() == 0 {
		unit := "firestarter-update-" + strconv.FormatInt(time.Now().Unix(), 10)
		out, err := exec.Command(sr, append(append([]string{"--unit", unit, "--collect", "--quiet",
			"--property", "KillMode=process"}, unitEnv()...), args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// Without systemd: a detached process in its own session.
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func flock(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
