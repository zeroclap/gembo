// Command e2e-browser serves what the browser tests of the operator's app run
// against (issue #273): Gembo's real API handlers over the recorded market data
// of the venues, with one user to sign in as. See README.md next to this file.
//
// It sends no order and reads no venue: it replays recordings, and it holds no
// exchange credential. It runs until it is interrupted, and exits non-zero when
// it cannot start or when a process of its stack dies.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/e2ebrowser"
)

const usageText = `e2e-browser: the API the browser tests run against.

Starts a throwaway redis-server, the replay market-data-collector and, for two
venues or more, arbitrage-worker, from the venues' recordings, and serves the
real API handlers over them with two users and a member of staff in memory, and
the real admin API for that member beside them. Once the API answers it has
written their sign-ins to -session-file, which it removes when it stops.

Needs the binaries of "make e2e-public-build" and redis-server in PATH.

Usage:
  e2e-browser -session-file FILE [flags]

Flags:
`

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("e2e-browser", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
	}
	var (
		cfg        e2ebrowser.Config
		exchanges  string
		webOrigins string
	)
	fs.StringVar(&cfg.BinDir, "bin-dir", "bin/e2e", "directory with the built market-data-collector-replay and arbitrage-worker")
	fs.StringVar(&cfg.ConfigPath, "config", "configs/config.yaml", "gembo config.yaml for the processes of the stack")
	fs.StringVar(&cfg.ExchangesRoot, "exchanges-root", "internal/exchanges", "directory with each venue's package, which holds its recording")
	fs.StringVar(&exchanges, "exchanges", "", "venues to replay, comma-separated (default: every venue with a recording)")
	fs.StringVar(&cfg.Listen, "listen", "127.0.0.1:0", "address the API serves on; the app is built to forward /api to one address (GEMBO_API_URL)")
	fs.StringVar(&webOrigins, "web-origin", "http://localhost:3000", "origin of the app under test, comma-separated for several: the API takes a session cookie only from these (issue #275)")
	fs.StringVar(&cfg.RedisServer, "redis-server", "redis-server", "redis-server executable")
	fs.StringVar(&cfg.ControlListen, "control-listen", "127.0.0.1:0", "address of the admin API and of a test's own switches (issue #396)")
	fs.StringVar(&cfg.SessionFile, "session-file", "", "file to write the URL and the sign-in of the run to, once the API answers (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || cfg.SessionFile == "" {
		_, _ = fmt.Fprintln(stderr, "e2e-browser: -session-file is required, and takes no other argument")
		return 2
	}
	for _, id := range strings.Split(exchanges, ",") {
		if id = strings.TrimSpace(id); id != "" {
			cfg.Exchanges = append(cfg.Exchanges, id)
		}
	}
	for _, o := range strings.Split(webOrigins, ",") {
		if o = strings.TrimSpace(o); o == "" {
			continue
		}
		origin, err := config.NormalizeWebOrigin(o)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "e2e-browser: -web-origin:", err)
			return 2
		}
		cfg.WebOrigins = append(cfg.WebOrigins, origin)
	}
	cfg.Log = stdout

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := e2ebrowser.Run(ctx, cfg); err != nil {
		_, _ = fmt.Fprintln(stderr, "e2e-browser:", err)
		return 1
	}
	return 0
}
