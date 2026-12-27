package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"firestarter/internal/update"
)

// Set at build time: -ldflags "-X main.version=... -X main.commit=...".
var (
	version = "dev"
	commit  = ""
)

func printVersion() {
	if commit != "" {
		fmt.Printf("firestarter %s (%s)\n", version, commit)
	} else {
		fmt.Printf("firestarter %s\n", version)
	}
}

// runUpdate implements `firestarter update [--check] [--yes] [--log FILE]`.
func runUpdate(dataDir string, args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	check := fs.Bool("check", false, "only show what an update would install")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	logPath := fs.String("log", "", "append the output to this file instead of the terminal")
	fs.Parse(args)

	cfg, err := update.LoadConfig()
	if err != nil {
		fail(err)
	}
	if cfg.DataDir != "" {
		dataDir = cfg.DataDir
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *logPath == "" {
		printVersion()
		s, err := update.Check(ctx, cfg, true)
		if err != nil {
			fail(err)
		}
		printStatus(s)
		if *check {
			return
		}
		if os.Geteuid() != 0 {
			fail(fmt.Errorf("run as root: sudo firestarter update"))
		}
		if !*yes {
			fmt.Print("Install it and restart FireStarter? VMs keep running. [y/N] ")
			ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
				fmt.Println("cancelled")
				return
			}
		}
	}
	var out io.Writer = os.Stdout
	if *logPath != "" {
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			fail(err)
		}
		defer f.Close()
		out = f
	}
	if err := update.Run(ctx, cfg, dataDir, out); err != nil {
		if *logPath == "" {
			fail(err)
		}
		os.Exit(1)
	}
}

func printStatus(s update.Status) {
	fmt.Printf("checkout:  %s (%s at %.12s)\n", s.SourceDir, s.Branch, s.Head)
	if s.Owner != "" {
		fmt.Printf("note:      the checkout belongs to %s, who decides what an update installs\n", s.Owner)
	}
	if s.Dirty {
		fmt.Println("note:      the checkout has uncommitted changes; they are built too")
	}
	switch {
	case s.Upstream == "":
		fmt.Println("upstream:  none (an update rebuilds the checkout as it is)")
	case s.FetchErr != "":
		fmt.Printf("upstream:  %s: %s\n", s.Upstream, s.FetchErr)
	case s.Behind == 0:
		fmt.Printf("upstream:  %s, nothing new\n", s.Upstream)
	default:
		fmt.Printf("upstream:  %s, %d new commit(s):\n", s.Upstream, s.Behind)
		for _, c := range s.Commits {
			fmt.Printf("  %s %s %s\n", c.Hash, c.Date, c.Subject)
		}
	}
	if s.Ahead > 0 {
		fmt.Printf("note:      %d local commit(s) are not on %s\n", s.Ahead, s.Upstream)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
