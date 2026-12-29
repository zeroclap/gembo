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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zeroclap/gembo/internal/config"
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

-opportunities is a run of its own, over several exchanges at once, with
arbitrage-worker beside the collector and the API: an opportunity pairs two
venues, so one venue's stack has none. It checks the opportunities the API
serves (issue #238):

  pairs     every pair of the exchanges has a funding and a spread opportunity
            for each required symbol
  spreads   each row's entry and exit spread rebuild from its own quotes, the
            exit spread is wider than the entry, and the book round trip is the
            entry less the exit
  legs      each row's legs hold valid books and are the pair's venues
  lag       in replay, the quotes of the required symbols change on every
            emission, and the quotes of the rows read are never more than
            -max-quote-lag behind the collector, at the 95th percentile of the
            polls: a change reaches an opportunity within that (issue #249)

In replay it runs every exchange that has a recording (override with -exchanges),
each replayed from its own. In live, -exchanges is required.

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

	// opportunities is a run of several exchanges: oppSpec says what to require
	// and fixturesDirs holds each exchange's recording (replay only).
	opportunities bool
	oppSpec       e2epublic.OpportunitySpec
	fixturesDirs  map[string]string
}

// exchangesRoot holds each exchange's package, which holds its recording.
var exchangesRoot = filepath.Join("internal", "exchanges")

// fixturesOf is where an exchange's recording is.
func fixturesOf(exchange string) string {
	return filepath.Join(exchangesRoot, exchange, "testdata", "fixtures")
}

// recordedExchanges lists the exchanges that have a recording and are not inactive
// (config.InactiveReason), which are the ones a replay run of several covers by default.
func recordedExchanges() []string {
	files, _ := filepath.Glob(fixturesOf("*") + string(filepath.Separator) + "markets.json")
	var ids []string
	for _, f := range files {
		id := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(f))))
		if _, off := config.InactiveReason(id); !off {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func splitList(list string) []string {
	var out []string
	for _, s := range strings.Split(list, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("e2e-public", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
	}

	var (
		o         options
		symbols   string
		exchanges string
		window    time.Duration
		maxLag    time.Duration
	)
	def := e2epublic.DefaultSpec("bybit")
	fs.StringVar(&def.Exchange, "exchange", "bybit", "exchange id to check")
	fs.StringVar(&o.mode, "mode", e2epublic.ModeLive, "live or replay")
	fs.StringVar(&symbols, "symbols", "", "required symbols, comma-separated (default: the exchange's BTC and ETH perpetuals, "+strings.Join(e2epublic.DefaultSymbols, ",")+")")
	fs.DurationVar(&window, "window", 0, "how long to observe the API once it is up (default 60s live, 10s replay)")
	fs.IntVar(&def.MinTickers, "min-tickers", def.MinTickers, "distinct valid ticker observations required per symbol")
	fs.DurationVar(&def.MaxTickerAge, "max-ticker-age", def.MaxTickerAge, "maximum age of a ticker (exchange timestamp to now)")
	fs.DurationVar(&def.MaxFundingAge, "max-funding-age", def.MaxFundingAge, "maximum age of a funding rate (fetch time to now)")
	fs.DurationVar(&def.PollInterval, "poll", def.PollInterval, "how often the API is read")
	fs.StringVar(&o.binDir, "bin-dir", "bin/e2e", "directory with the built api, market-data-collector and market-data-collector-replay")
	fs.StringVar(&o.configPath, "config", "configs/config.yaml", "gembo config.yaml for the processes under test")
	fs.StringVar(&o.fixturesDir, "fixtures", "", "replay fixture directory (default internal/exchanges/<exchange>/testdata/fixtures)")
	fs.StringVar(&o.redisServer, "redis-server", "redis-server", "redis-server executable")
	fs.BoolVar(&o.opportunities, "opportunities", false, "check the opportunities of several exchanges run together with arbitrage-worker, not one exchange's data")
	fs.DurationVar(&maxLag, "max-quote-lag", e2epublic.DefaultMaxQuoteLag, "with -opportunities in replay mode: how far behind the collector the quotes of the rows read may be, at the 95th percentile of the polls, which is how long a change of a quote may take to be served (0 does not check it)")
	fs.StringVar(&exchanges, "exchanges", "", "with -opportunities: the exchange ids to run together, comma-separated (default in replay: every exchange with a recording)")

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

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["symbols"] {
		def.Symbols = splitList(symbols)
	} else {
		def.Symbols = e2epublic.SymbolsOf(def.Exchange)
	}
	if o.opportunities {
		return parseOpportunityFlags(o, def, exchanges, maxLag, set)
	}
	if set["exchanges"] {
		return o, errors.New("-exchanges needs -opportunities; a run of one exchange names it with -exchange")
	}
	if set["max-quote-lag"] {
		return o, errors.New("-max-quote-lag needs -opportunities")
	}
	if o.fixturesDir == "" {
		o.fixturesDir = filepath.Join("internal", "exchanges", def.Exchange, "testdata", "fixtures")
	}
	o.spec = def
	return o, o.spec.Validate()
}

// parseOpportunityFlags finishes the options of a run of several exchanges. set
// names the flags the command line gave, because a flag of a run of one that is
// given here would be ignored, which is never what its author meant.
func parseOpportunityFlags(o options, def e2epublic.Spec, exchanges string, maxLag time.Duration, set map[string]bool) (options, error) {
	for _, name := range []string{"exchange", "fixtures", "min-tickers"} {
		if set[name] {
			return o, fmt.Errorf("-%s is for a run of one exchange and does nothing with -opportunities; name the exchanges with -exchanges", name)
		}
	}
	ids := splitList(exchanges)
	if len(ids) == 0 && o.mode == e2epublic.ModeReplay {
		ids = recordedExchanges()
	}
	if len(ids) == 0 {
		return o, errors.New("-exchanges is required with -opportunities, for there is no recording to take them from")
	}
	spec := e2epublic.DefaultOpportunitySpec(ids)
	spec.Symbols, spec.Window = def.Symbols, def.Window
	spec.MaxTickerAge, spec.MaxFundingAge = def.MaxTickerAge, def.MaxFundingAge
	if set["poll"] {
		spec.PollInterval = def.PollInterval
	}
	// How long a change of a quote takes is asked of a replay, which is made to
	// change the quotes. Live quotes change as the venues please.
	switch {
	case o.mode == e2epublic.ModeLive && set["max-quote-lag"] && maxLag > 0:
		return o, errors.New("-max-quote-lag needs -mode replay: the quotes of a live run change as the venues please, and a run that does not make them change cannot say how long one takes")
	case o.mode == e2epublic.ModeLive:
		spec.MaxQuoteLag = 0
	default:
		spec.MaxQuoteLag = maxLag
	}
	o.oppSpec = spec
	o.fixturesDirs = map[string]string{}
	for _, id := range ids {
		o.fixturesDirs[id] = fixturesOf(id)
	}
	return o, spec.Validate()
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

	if o.opportunities {
		return runOpportunities(ctx, o, stdout, stderr)
	}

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

// runOpportunities is the run of several exchanges.
func runOpportunities(ctx context.Context, o options, stdout, stderr io.Writer) int {
	rep, err := e2epublic.RunOpportunities(ctx, e2epublic.OpportunityRunConfig{
		Spec: o.oppSpec,
		Stack: e2epublic.StackConfig{
			Mode:         o.mode,
			BinDir:       o.binDir,
			ConfigPath:   o.configPath,
			FixturesDirs: o.fixturesDirs,
			RedisServer:  o.redisServer,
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
