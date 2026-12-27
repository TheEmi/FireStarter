package main

// The firestarter command line client: the same binary as the server, talking
// to its HTTP API with the API token from Settings → General.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

const cliUsage = `Client commands (talk to a FireStarter server with its API token):
  login [--url URL] [--token TOKEN]   save the server URL and API token
  apps                                list applications
  status APP                          state, address and live deployment of an app
  deploy APP [--commit SHA] [--detach] build and roll out; follows the build log
  deployments APP                     recent deployments
  logs APP [-f] [--deployment ID]     build log of the latest (or given) deployment
  console APP [-f]                    serial console output of the VM
  start|stop|restart|sleep|wake APP   control the VM
  rollback APP DEPLOYMENT             boot an earlier deployment again
  env APP                             print the environment variables as a .env file
  env set APP KEY=VALUE...            set environment variables
  env unset APP KEY...                remove environment variables
  shell APP                           interactive shell in the VM (microVMs)
  exec APP -- COMMAND [ARGS...]       run a command in the VM and print its output

APP is an application name or id. Credentials come from FIRESTARTER_URL and
FIRESTARTER_TOKEN, or from the file written by login (~/.config/firestarter/cli.json).
`

var cliCommands = map[string]bool{
	"login": true, "apps": true, "status": true, "deploy": true, "deployments": true, "logs": true,
	"console": true, "start": true, "stop": true, "restart": true, "sleep": true, "wake": true,
	"rollback": true, "env": true, "shell": true, "exec": true,
}

type cliConfig struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

func cliConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "firestarter", "cli.json")
}

func loadCLIConfig() cliConfig {
	var c cliConfig
	if raw, err := os.ReadFile(cliConfigPath()); err == nil {
		json.Unmarshal(raw, &c)
	}
	if v := os.Getenv("FIRESTARTER_URL"); v != "" {
		c.URL = v
	}
	if v := os.Getenv("FIRESTARTER_TOKEN"); v != "" {
		c.Token = v
	}
	if c.URL == "" {
		c.URL = "http://127.0.0.1:8080"
	}
	c.URL = strings.TrimRight(c.URL, "/")
	return c
}

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "firestarter: "+format+"\n", a...)
	os.Exit(1)
}

// runCLI runs a client command; it never returns.
func runCLI(args []string) {
	cmd, rest := args[0], args[1:]
	if cmd == "login" {
		cliLogin(rest)
		os.Exit(0)
	}
	c := &client{cfg: loadCLIConfig(), http: &http.Client{Timeout: 60 * time.Second}}
	if c.cfg.Token == "" {
		die("no API token: run `firestarter login` (create a token under Settings → General) or set FIRESTARTER_TOKEN")
	}
	need := func(n int, usage string) {
		if len(rest) < n {
			die("usage: firestarter %s %s", cmd, usage)
		}
	}
	switch cmd {
	case "apps":
		c.apps()
	case "status":
		need(1, "APP")
		c.status(rest[0])
	case "deploy":
		fs := flag.NewFlagSet("deploy", flag.ExitOnError)
		commit := fs.String("commit", "", "deploy this commit instead of the branch head")
		detach := fs.Bool("detach", false, "do not follow the build log")
		app, flags := splitApp(rest, "deploy APP [--commit SHA] [--detach]")
		fs.Parse(flags)
		c.deploy(app, *commit, !*detach)
	case "deployments":
		need(1, "APP")
		c.deployments(rest[0])
	case "logs":
		fs := flag.NewFlagSet("logs", flag.ExitOnError)
		follow := fs.Bool("f", false, "follow until the deployment finishes")
		dep := fs.String("deployment", "", "deployment id (default: latest)")
		app, flags := splitApp(rest, "logs APP [-f] [--deployment ID]")
		fs.Parse(flags)
		c.logs(app, *dep, *follow)
	case "console":
		fs := flag.NewFlagSet("console", flag.ExitOnError)
		follow := fs.Bool("f", false, "keep printing new output")
		app, flags := splitApp(rest, "console APP [-f]")
		fs.Parse(flags)
		a := c.findApp(app)
		c.tail("/api/apps/"+a.ID+"/console", func() bool { return *follow })
	case "start", "stop", "restart", "sleep", "wake":
		need(1, "APP")
		a := c.findApp(rest[0])
		c.do("POST", "/api/apps/"+a.ID+"/"+cmd, nil, nil)
		fmt.Printf("%s: %s requested\n", a.Name, cmd)
	case "rollback":
		need(2, "APP DEPLOYMENT")
		a := c.findApp(rest[0])
		c.do("POST", "/api/deployments/"+rest[1]+"/redeploy", nil, nil)
		fmt.Printf("%s: deployment %s is live again\n", a.Name, rest[1])
	case "env":
		c.env(rest)
	case "shell":
		need(1, "APP")
		os.Exit(c.shell(c.findApp(rest[0]).ID, nil, true))
	case "exec":
		app, argv := rest, []string(nil)
		for i, a := range rest {
			if a == "--" {
				app, argv = rest[:i], rest[i+1:]
				break
			}
		}
		if len(app) != 1 || len(argv) == 0 {
			die("usage: firestarter exec APP -- COMMAND [ARGS...]")
		}
		os.Exit(c.shell(c.findApp(app[0]).ID, argv, false))
	}
	os.Exit(0)
}

// splitApp takes the APP argument wherever it is among the flags.
func splitApp(args []string, usage string) (string, []string) {
	for i, a := range args {
		if !strings.HasPrefix(a, "-") && (i == 0 || !flagTakesValue(args[i-1])) {
			return a, append(append([]string{}, args[:i]...), args[i+1:]...)
		}
	}
	die("usage: firestarter %s", usage)
	return "", nil
}

func flagTakesValue(f string) bool {
	return (f == "--commit" || f == "-commit" || f == "--deployment" || f == "-deployment") && !strings.Contains(f, "=")
}

func cliLogin(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	cur := loadCLIConfig()
	u := fs.String("url", cur.URL, "FireStarter URL, e.g. https://fs.example.com")
	tok := fs.String("token", "", "API token (Settings → General); prompted for when omitted")
	fs.Parse(args)
	if *tok == "" {
		fmt.Fprint(os.Stderr, "API token: ")
		line, err := readSecretLine()
		if err != nil {
			die("%v", err)
		}
		*tok = line
	}
	cfg := cliConfig{URL: strings.TrimRight(*u, "/"), Token: strings.TrimSpace(*tok)}
	c := &client{cfg: cfg, http: &http.Client{Timeout: 20 * time.Second}}
	var apps []cliApp
	c.do("GET", "/api/apps", nil, &apps)
	p := cliConfigPath()
	os.MkdirAll(filepath.Dir(p), 0o700)
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		die("save %s: %v", p, err)
	}
	fmt.Printf("Logged in to %s (%d applications). Saved to %s\n", cfg.URL, len(apps), p)
}

// ---------------- API client ----------------

type client struct {
	cfg  cliConfig
	http *http.Client
}

type cliApp struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Group            string `json:"group"`
	Kind             string `json:"kind"`
	RepoURL          string `json:"repo_url"`
	Image            string `json:"image"`
	Branch           string `json:"branch"`
	ActiveDeployment string `json:"active_deployment"`
	Building         bool   `json:"building"`
	Net              struct {
		IP      string   `json:"ip"`
		Domains []string `json:"domains"`
	} `json:"net"`
	Runtime struct {
		VCPUs    int `json:"vcpus"`
		MemoryMB int `json:"memory_mb"`
	} `json:"runtime"`
	Status struct {
		State    string `json:"state"`
		PID      int    `json:"pid"`
		LastExit string `json:"last_exit"`
	} `json:"status"`
}

type cliDeployment struct {
	ID         string     `json:"id"`
	Commit     string     `json:"commit"`
	Message    string     `json:"message"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	Error      string     `json:"error"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

func (d cliDeployment) active() bool {
	return d.Status == "queued" || d.Status == "building" || d.Status == "starting"
}

func (c *client) do(method, path string, body, out any) {
	if err := c.try(method, path, body, out); err != nil {
		die("%v", err)
	}
}

func (c *client) try(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.cfg.URL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach %s: %v", c.cfg.URL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("the API token was rejected (run `firestarter login` again)")
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *client) findApp(nameOrID string) cliApp {
	var apps []cliApp
	c.do("GET", "/api/apps", nil, &apps)
	var match []cliApp
	for _, a := range apps {
		if a.ID == nameOrID {
			return a
		}
		if strings.EqualFold(a.Name, nameOrID) {
			match = append(match, a)
		}
	}
	switch len(match) {
	case 0:
		die("no application named %q (see `firestarter apps`)", nameOrID)
	case 1:
		return match[0]
	}
	ids := []string{}
	for _, a := range match {
		ids = append(ids, a.ID)
	}
	die("%d applications are named %q; use an id: %s", len(match), nameOrID, strings.Join(ids, ", "))
	return cliApp{}
}

func source(a cliApp) string {
	if a.Image != "" {
		return a.Image
	}
	return strings.TrimPrefix(strings.TrimPrefix(a.RepoURL, "https://"), "http://") + "@" + a.Branch
}

func state(a cliApp) string {
	if a.Building {
		return "deploying"
	}
	if a.Status.State == "stopped" && a.ActiveDeployment == "" {
		return "not deployed"
	}
	return a.Status.State
}

func (c *client) apps() {
	var apps []cliApp
	c.do("GET", "/api/apps", nil, &apps)
	sort.SliceStable(apps, func(i, j int) bool {
		if apps[i].Group != apps[j].Group {
			return apps[i].Group != "" && (apps[j].Group == "" || apps[i].Group < apps[j].Group)
		}
		return apps[i].Name < apps[j].Name
	})
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tGROUP\tKIND\tSTATE\tADDRESS\tSOURCE\tID")
	for _, a := range apps {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.Name, dash(a.Group), a.Kind, state(a), a.Net.IP, source(a), a.ID)
	}
	w.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (c *client) status(name string) {
	a := c.findApp(name)
	var full cliApp
	c.do("GET", "/api/apps/"+a.ID, nil, &full)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "Name\t%s (%s)\n", full.Name, full.ID)
	if full.Group != "" {
		fmt.Fprintf(w, "Group\t%s\n", full.Group)
	}
	fmt.Fprintf(w, "Kind\t%s\n", full.Kind)
	fmt.Fprintf(w, "State\t%s\n", state(full))
	if full.Status.PID > 0 {
		fmt.Fprintf(w, "PID\t%d\n", full.Status.PID)
	}
	fmt.Fprintf(w, "Address\t%s\n", full.Net.IP)
	if len(full.Net.Domains) > 0 {
		fmt.Fprintf(w, "Domains\t%s\n", strings.Join(full.Net.Domains, ", "))
	}
	fmt.Fprintf(w, "Resources\t%d vCPU, %d MiB\n", full.Runtime.VCPUs, full.Runtime.MemoryMB)
	fmt.Fprintf(w, "Source\t%s\n", source(full))
	fmt.Fprintf(w, "Live deployment\t%s\n", dash(full.ActiveDeployment))
	if full.Status.LastExit != "" {
		fmt.Fprintf(w, "Last exit\t%s\n", full.Status.LastExit)
	}
	w.Flush()
}

func (c *client) deploy(name, commit string, follow bool) {
	a := c.findApp(name)
	var d cliDeployment
	c.do("POST", "/api/apps/"+a.ID+"/deploy", map[string]string{"commit": commit}, &d)
	fmt.Fprintf(os.Stderr, "deployment %s of %s started\n", d.ID, a.Name)
	if !follow {
		return
	}
	final := c.followDeployment(a.ID, d.ID)
	if final.Status != "running" {
		die("deployment %s %s: %s", d.ID, final.Status, final.Error)
	}
}

// followDeployment prints the build log until the deployment has finished.
func (c *client) followDeployment(appID, depID string) cliDeployment {
	var final cliDeployment
	c.tail("/api/deployments/"+depID+"/log", func() bool {
		var deps []cliDeployment
		if c.try("GET", "/api/apps/"+appID+"/deployments", nil, &deps) != nil {
			return true
		}
		for _, d := range deps {
			if d.ID == depID {
				final = d
				return d.active()
			}
		}
		return false
	})
	return final
}

// tail prints a log endpoint ({data, offset}) and keeps polling while more() is true.
func (c *client) tail(path string, more func() bool) {
	off := int64(0)
	for {
		var chunk struct {
			Data   string `json:"data"`
			Offset int64  `json:"offset"`
		}
		c.do("GET", fmt.Sprintf("%s?offset=%d", path, off), nil, &chunk)
		os.Stdout.WriteString(chunk.Data)
		off = chunk.Offset
		if chunk.Data != "" {
			continue // there may be more right away
		}
		if !more() {
			// One last read: lines written just before the end.
			c.do("GET", fmt.Sprintf("%s?offset=%d", path, off), nil, &chunk)
			os.Stdout.WriteString(chunk.Data)
			return
		}
		time.Sleep(time.Second)
	}
}

func (c *client) deployments(name string) {
	a := c.findApp(name)
	var deps []cliDeployment
	c.do("GET", "/api/apps/"+a.ID+"/deployments", nil, &deps)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATUS\tCOMMIT\tTRIGGER\tCREATED\tMESSAGE")
	for _, d := range deps {
		commit := d.Commit
		if len(commit) > 7 {
			commit = commit[:7]
		}
		msg := strings.SplitN(d.Message, "\n", 2)[0]
		if len(msg) > 60 {
			msg = msg[:60] + "…"
		}
		live := ""
		if d.ID == a.ActiveDeployment {
			live = " (live)"
		}
		fmt.Fprintf(w, "%s\t%s%s\t%s\t%s\t%s\t%s\n", d.ID, d.Status, live, dash(commit), d.Trigger, d.CreatedAt.Local().Format("2006-01-02 15:04"), msg)
	}
	w.Flush()
}

func (c *client) logs(name, depID string, follow bool) {
	a := c.findApp(name)
	if depID == "" {
		var deps []cliDeployment
		c.do("GET", "/api/apps/"+a.ID+"/deployments", nil, &deps)
		if len(deps) == 0 {
			die("%s has no deployments yet", a.Name)
		}
		depID = deps[0].ID
	}
	if follow {
		c.followDeployment(a.ID, depID)
		return
	}
	c.tail("/api/deployments/"+depID+"/log", func() bool { return false })
}

// ---------------- env ----------------

func (c *client) env(args []string) {
	if len(args) == 0 {
		die("usage: firestarter env APP | env set APP KEY=VALUE... | env unset APP KEY...")
	}
	sub := args[0]
	if sub != "set" && sub != "unset" {
		c.envList(c.findApp(sub).ID)
		return
	}
	var keep []string
	for _, a := range args[1:] {
		if a != "--secret" && a != "-secret" { // every variable is encrypted now
			keep = append(keep, a)
		}
	}
	if len(keep) < 2 {
		die("usage: firestarter env %s APP %s", sub, map[string]string{"set": "KEY=VALUE...", "unset": "KEY..."}[sub])
	}
	a := c.findApp(keep[0])
	var app map[string]any
	c.do("GET", "/api/apps/"+a.ID, nil, &app)
	rt, _ := app["runtime"].(map[string]any)
	vars := map[string]any{}
	for k, v := range c.envValues(a.ID) {
		vars[k] = v
	}
	for _, kv := range keep[1:] {
		if sub == "set" {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				die("%q is not KEY=VALUE", kv)
			}
			vars[k] = v
		} else {
			if _, ok := vars[kv]; !ok {
				die("%s has no environment variable %s", a.Name, kv)
			}
			delete(vars, kv)
		}
	}
	rt["env"], rt["secrets"] = nil, vars
	c.do("PUT", "/api/apps/"+a.ID+"?env=exact", app, nil)
	fmt.Printf("%s: saved; restart the app (firestarter restart %s) to apply\n", a.Name, a.Name)
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func (c *client) envValues(id string) map[string]string {
	var r struct {
		Env map[string]string `json:"env"`
	}
	c.do("GET", "/api/apps/"+id+"/env", nil, &r)
	return r.Env
}

// envList prints the variables as a .env file: firestarter env web > .env
func (c *client) envList(id string) {
	env := c.envValues(id)
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Println(envLine(k, env[k]))
	}
}

// envLine formats KEY=value, double-quoting values a .env parser (or a
// shell) would otherwise split or expand.
func envLine(k, v string) string {
	plain := true
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./~-", r)) {
			plain = false
			break
		}
	}
	if plain {
		return k + "=" + v
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`", "\n", `\n`)
	return k + `="` + r.Replace(v) + `"`
}

func readSecretLine() (string, error) {
	restore, err := noEcho(int(os.Stdin.Fd()))
	if err == nil {
		defer func() { restore(); fmt.Fprintln(os.Stderr) }()
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no token entered")
	}
	return strings.TrimSpace(line), nil
}

// wsURL turns the server URL into the WebSocket URL of path.
func (c *client) wsURL(path string) (string, string, error) {
	u, err := url.Parse(c.cfg.URL)
	if err != nil {
		return "", "", err
	}
	origin := u.Scheme + "://" + u.Host
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	return strings.TrimRight(u.String(), "/") + path, origin, nil
}
