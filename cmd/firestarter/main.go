// Command firestarter is a self-hosted PaaS for Firecracker microVMs and
// kraft-built unikernels.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"

	"firestarter/internal/deploy"
	"firestarter/internal/monitor"
	"firestarter/internal/netmgr"
	"firestarter/internal/notify"
	"firestarter/internal/proxy"
	"firestarter/internal/server"
	"firestarter/internal/store"
	"firestarter/web"
)

func main() {
	listen := flag.String("listen", envOr("FIRESTARTER_LISTEN", ":8080"), "address of the dashboard and API")
	dataDir := flag.String("data", envOr("FIRESTARTER_DATA", defaultDataDir()), "state directory")
	domain := flag.String("domain", envOr("FIRESTARTER_DOMAIN", ""), "serve the dashboard on this domain with HTTPS (built-in proxy + Let's Encrypt); only applied while no dashboard domain is configured")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: firestarter [flags]                 run the server\n"+
			"       firestarter [flags] reset-password  set a new random dashboard password\n"+
			"       firestarter [flags] setup-code      print the one-time code that the first setup needs\n"+
			"       firestarter update [--check] [--yes] pull the recorded checkout, rebuild and restart (as root)\n"+
			"       firestarter version                 print the version\n"+
			"       firestarter [flags] import-volume APP VOLUME FOLDER|FILE.zip  fill a volume with files (app stopped)\n"+
			"       firestarter COMMAND ...             client, see below\n\nserver flags:\n")
		flag.PrintDefaults()
		fmt.Fprintf(flag.CommandLine.Output(), "\n%s", cliUsage)
	}
	flag.Parse()

	switch flag.Arg(0) {
	case "":
	case "reset-password":
		resetPassword(*dataDir)
		return
	case "setup-code":
		printSetupCode(*dataDir)
		return
	case "update":
		runUpdate(*dataDir, flag.Args()[1:])
		return
	case "import-volume":
		importVolume(*dataDir, flag.Args()[1:])
		return
	case "version":
		printVersion()
		return
	case "help":
		flag.CommandLine.SetOutput(os.Stdout)
		flag.Usage()
		return
	default:
		if cliCommands[flag.Arg(0)] {
			runCLI(flag.Args())
		}
		flag.Usage()
		os.Exit(2)
	}

	if os.Geteuid() != 0 {
		log.Println("warning: firestarter is not running as root; creating bridges, taps and nftables rules will fail")
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	migrateDB(*dataDir)
	st, err := store.Open(filepath.Join(*dataDir, "firestarter.db"))
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer st.Close()

	if *domain != "" {
		seedDomain(st, *domain)
	}
	preflight(st.Settings())
	var pw string
	if st.GetKV("password", &pw); pw == "" {
		code, err := server.EnsureSetupCode(*dataDir)
		if err != nil {
			log.Fatalf("setup code: %v", err)
		}
		log.Printf("not set up yet: open the dashboard and enter the setup code %s (also in %s)", code, server.SetupCodePath(*dataDir))
	}

	nm := netmgr.New()
	dm := deploy.New(st, *dataDir, nm)
	dm.DHCP = &netmgr.DHCPServer{Lookup: dm.DHCPLease, Network: func() store.NetworkSettings { return st.Settings().Network }}
	host, _ := os.Hostname()
	nt := notify.New(st.Settings, host)
	nt.AppConfig = func(id string) *store.NotifySettings {
		a, err := st.App(id)
		if err != nil || !a.Notify.Custom {
			return nil
		}
		return &a.Notify.NotifySettings
	}
	dm.Notify = nt
	if err := dm.Init(); err != nil {
		log.Printf("init: %v (fix it in Settings → Network)", err)
	}

	mon := monitor.New(*dataDir, dm.Targets)
	stop := make(chan struct{})
	go mon.Run(stop)

	px := proxy.New(*dataDir, dm.Routes)
	px.Waker = dm
	srv := &server.Server{Store: st, Deploy: dm, Monitor: mon, Proxy: px, UI: web.FS(), Listen: *listen, Notify: nt, DataDir: *dataDir,
		Version: version, Commit: commit}
	handler := srv.Handler()
	px.Dashboard = handler
	if err := px.Apply(st.Settings().Proxy); err != nil {
		log.Printf("proxy: %v", err)
	}

	hs := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		log.Printf("firestarter %s dashboard on %s (data in %s)", version, *listen, *dataDir)
		if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutting down (VMs keep running and are reattached on next start)")
	close(stop)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hs.Shutdown(ctx)
}

// resetPassword replaces the dashboard password with a random one and ends
// all sessions. Apps, sources and settings are untouched. It is safe to run
// while the server is running.
func resetPassword(dataDir string) {
	db := filepath.Join(dataDir, "firestarter.db")
	if _, err := os.Stat(db); err != nil {
		if _, lerr := os.Stat(filepath.Join(dataDir, "watcher.db")); lerr == nil {
			migrateDB(dataDir)
		} else {
			log.Fatalf("no database in %s (%v); pass -data <dir>", dataDir, err)
		}
	}
	st, err := store.Open(db)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer st.Close()
	pw := store.RandomSecret(10)
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		log.Fatal(err)
	}
	if err := st.PutKV("password", string(h)); err != nil {
		log.Fatalf("save password: %v", err)
	}
	if err := st.DeleteSessions(); err != nil {
		log.Printf("signing out existing sessions failed: %v", err)
	}
	fmt.Printf("New dashboard password: %s\nAll sessions were signed out. Change it under Settings after logging in.\n", pw)
}

// defaultDataDir is /var/lib/firestarter, or the directory of an install from
// before the rename to FireStarter (/var/lib/watcher) if only that one exists.
func defaultDataDir() string {
	const dir, legacy = "/var/lib/firestarter", "/var/lib/watcher"
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(legacy, "watcher.db")); err == nil {
			log.Printf("using %s from before the rename; move it to %s when convenient", legacy, dir)
			return legacy
		}
	}
	return dir
}

// migrateDB renames watcher.db (and its WAL files) from before the rename.
func migrateDB(dir string) {
	if _, err := os.Stat(filepath.Join(dir, "firestarter.db")); !os.IsNotExist(err) {
		return
	}
	if _, err := os.Stat(filepath.Join(dir, "watcher.db")); err != nil {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		old := filepath.Join(dir, "watcher.db"+suffix)
		if _, err := os.Stat(old); err == nil {
			if err := os.Rename(old, filepath.Join(dir, "firestarter.db"+suffix)); err != nil {
				log.Fatalf("rename %s: %v", old, err)
			}
		}
	}
	log.Printf("renamed watcher.db to firestarter.db in %s", dir)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// seedDomain sets up the dashboard domain from -domain on first use: the
// built-in proxy serves it with a Let's Encrypt certificate. Once a dashboard
// domain is configured the flag is ignored; change it in Settings.
func seedDomain(st *store.Store, domain string) {
	s := st.Settings()
	if s.Proxy.DashboardDomain != "" {
		return
	}
	s.Proxy.DashboardDomain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	s.Proxy.Enabled = true
	if s.Proxy.Builtin() {
		s.Proxy.ACME = true
	}
	if s.PublicURL == "" || strings.HasPrefix(s.PublicURL, "http://localhost") {
		s.PublicURL = "https://" + s.Proxy.DashboardDomain
	}
	if err := st.SaveSettings(s); err != nil {
		log.Fatalf("save settings: %v", err)
	}
	log.Printf("dashboard domain set to %s", s.Proxy.DashboardDomain)
}

// printSetupCode prints the code a fresh install's setup form asks for.
func printSetupCode(dataDir string) {
	st, err := store.Open(filepath.Join(dataDir, "firestarter.db"))
	if err != nil {
		log.Fatalf("open database: %v (pass -data <dir>)", err)
	}
	defer st.Close()
	var pw string
	if st.GetKV("password", &pw); pw != "" {
		fmt.Println("already set up; use reset-password if you lost the password")
		return
	}
	code, err := server.EnsureSetupCode(dataDir)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(code)
}

func preflight(s store.Settings) {
	if _, err := os.Stat("/dev/kvm"); err != nil {
		log.Println("warning: /dev/kvm not available; Firecracker cannot run VMs")
	}
	for _, bin := range []string{s.Build.FirecrackerBin, s.Build.KraftBin, "git", "ip", "nft"} {
		if _, err := exec.LookPath(bin); err != nil {
			log.Printf("warning: %s not found in PATH", bin)
		}
	}
	if _, err := exec.LookPath(s.Build.DockerBin); err != nil {
		log.Printf("note: %s not found; Dockerfile-based microVMs are unavailable", s.Build.DockerBin)
	}
}
