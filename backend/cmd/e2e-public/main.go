// Command e2e-public answers one question for an operator or CI: is an
// exchange's public perpetual market data (markets, top-of-book tickers,
// funding rates) correct and fresh right now, as served by gembo?
//
// It starts Redis, market-data-collector and api with no exchange or account
// credentials and no Postgres, with GEMBO_ENV=ci and random ephemeral secrets.
// It lets data flow for a bounded window and checks what the API serves. See
// `e2e-public -h`, README.md next to this file, and `make e2e-public`.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zeroclap/gembo/internal/e2epublic"
)

// commit identifies the build in the evidence summary. Set with
// -ldflags "-X main.commit=<sha>" (the Makefile and the Dockerfile do).
var commit = "unknown"

const usageText = `e2e-public: is the exchange's public perpetual market data correct and fresh right now?

Starts Redis, market-data-collector and api (no exchange or account
credentials, no Postgres, GEMBO_ENV=ci, random secrets per run), lets data flow for
a bounded window, and checks what the API serves:

  markets   each required symbol is present, an active perpetual, with contract
            size and fees
  tickers   at least -min-tickers distinct valid observations per required
            symbol: bid > 0, ask > 0, bid < ask, exchange timestamp present,
            age under -max-ticker-age
  funding   interval and next funding time known (never guessed), next funding
            time ahead within one interval, fetched under -max-funding-age ago
  history   the venue's funding settlements of the last 7 days, read through its
            adapter: present, in order, none missing (Bybit, Binance, OKX, Gate)
  readback  what the API serves equals what the collector stored in Redis

It exits non-zero on missing, stale, invalid or unknown data and prints a short
evidence summary either way.

Modes:
  live    the real exchange network. Needs non-US egress for Bybit and Binance.
  replay  recorded fixtures (internal/exchanges/<exchange>/testdata/fixtures)
          behind the real collector, Redis and API. Deterministic; no network.

Exit status: 0 all checks passed, 1 a check failed, 2 the run could not be
carried out (bad flags, missing binary or redis-server, interrupted).

Needs the binaries from "make e2e-public-build" (done by "make e2e-public")
and a redis-server executable in PATH.

Usage:
  e2e-public [flags]

Flags:
`

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// options are the parsed command line.
type options struct {
	spec        e2epublic.Spec
	mode        string
	binDir      string
	configPath  string
	fixturesDir string
	redisServer string
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("e2e-public", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
	}

	var (
		o       options
		symbols string
		window  time.Duration
	)
	def := e2epublic.DefaultSpec("bybit")
	fs.StringVar(&def.Exchange, "exchange", "bybit", "exchange id to check")
	fs.StringVar(&o.mode, "mode", e2epublic.ModeLive, "live or replay")
	fs.StringVar(&symbols, "symbols", strings.Join(e2epublic.DefaultSymbols, ","), "required symbols, comma-separated")
	fs.DurationVar(&window, "window", 0, "how long to observe the API once it is up (default 60s live, 10s replay)")
	fs.IntVar(&def.MinTickers, "min-tickers", def.MinTickers, "distinct valid ticker observations required per symbol")
	fs.DurationVar(&def.MaxTickerAge, "max-ticker-age", def.MaxTickerAge, "maximum age of a ticker (exchange timestamp to now)")
	fs.DurationVar(&def.MaxFundingAge, "max-funding-age", def.MaxFundingAge, "maximum age of a funding rate (fetch time to now)")
	fs.DurationVar(&def.PollInterval, "poll", def.PollInterval, "how often the API is read")
	fs.StringVar(&o.binDir, "bin-dir", "bin/e2e", "directory with the built api, market-data-collector and market-data-collector-replay")
	fs.StringVar(&o.configPath, "config", "configs/config.yaml", "gembo config.yaml for the processes under test")
	fs.StringVar(&o.fixturesDir, "fixtures", "", "replay fixture directory (default internal/exchanges/<exchange>/testdata/fixtures)")
	fs.StringVar(&o.redisServer, "redis-server", "redis-server", "redis-server executable")

	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	switch o.mode {
	case e2epublic.ModeLive, e2epublic.ModeReplay:
	default:
		return o, fmt.Errorf("-mode must be %q or %q, got %q", e2epublic.ModeLive, e2epublic.ModeReplay, o.mode)
	}
	if window == 0 {
		window = 60 * time.Second
		if o.mode == e2epublic.ModeReplay {
			window = 10 * time.Second
		}
	}
	def.Window = window
	def.Symbols = nil
	for _, s := range strings.Split(symbols, ",") {
		if s = strings.TrimSpace(s); s != "" {
			def.Symbols = append(def.Symbols, s)
		}
	}
	if o.fixturesDir == "" {
		o.fixturesDir = filepath.Join("internal", "exchanges", def.Exchange, "testdata", "fixtures")
	}
	o.spec = def
	return o, o.spec.Validate()
}

func realMain(args []string, stdout, stderr io.Writer) int {
	o, err := parseFlags(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "e2e-public: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rep, err := e2epublic.Run(ctx, e2epublic.RunConfig{
		Spec: o.spec,
		Stack: e2epublic.StackConfig{
			Mode:        o.mode,
			BinDir:      o.binDir,
			ConfigPath:  o.configPath,
			FixturesDir: o.fixturesDir,
			RedisServer: o.redisServer,
		},
		Commit: commit,
		Out:    stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "e2e-public: %v\n", err)
		return 2
	}

	rep.WriteSummary(stdout)
	if !rep.Passed() {
		return 1
	}
	return 0
}
