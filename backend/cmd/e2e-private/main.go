// e2e-private runs the whole path an operator uses on the CI test accounts, with
// real orders (issue #74): it starts Redis, Postgres, both collectors, the API,
// the worker and position-manager under the ci profile, picks the cheapest markets
// that pass the owner's rules, opens and closes positions through the API, and
// checks what the API, the database and each venue say. Whatever happens, it ends
// with every account flat. See README.md.
//
// It needs the keys of the test accounts in the environment (the ones
// private-smoke reads) and nothing else. It prints no key, no account ID and no
// balance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	binanceex "github.com/zeroclap/gembo/internal/exchanges/binance"
	bybitex "github.com/zeroclap/gembo/internal/exchanges/bybit"
	okxex "github.com/zeroclap/gembo/internal/exchanges/okx"
)

// commit is set at build time (-X main.commit=...).
var commit = "unknown"

const (
	exitPass  = 0
	exitFail  = 1
	exitUsage = 2
)

// options are what the flags say besides the spec.
type options struct {
	spec        e2eprivate.Spec
	binDir      string
	configPath  string
	redisServer string
	postgresURL string
	postgresBin string
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv, os.Stdout, os.Stderr, run))
}

// runner carries a run out; a test replaces it.
type runner func(ctx context.Context, o options, getenv func(string) string, out io.Writer) (e2eprivate.Report, error)

// realMain is main with its dependencies.
func realMain(args []string, getenv func(string) string, stdout, stderr io.Writer, do runner) int {
	o, err := parseFlags(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return exitPass
	case err != nil:
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := do(ctx, o, getenv, stdout)
	if err != nil {
		// Nothing was sent: the stack did not come up, or a key is missing.
		_, _ = fmt.Fprintf(stderr, "e2e-private: %v\n", err)
		return exitFail
	}
	report.WriteSummary(stdout)
	if report.Passed() {
		return exitPass
	}
	return exitFail
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("e2e-private", flag.ContinueOnError)
	fs.SetOutput(stderr)
	suites := fs.String("suites", "all", "suites to run, separated by commas: "+strings.Join(e2eprivate.AllSuites, ", ")+", or all. A suite named here must run: one that cannot is a failure")
	pairs := fs.String("pairs", "all", "pairs of venues the two-venue suites cover: all, cover (two pairs that together trade every venue) or one (the cheapest)")
	symbol := fs.String("symbol", "", "restrict the selection to one market, to repeat a run; it must still pass the rules")
	closeLeftovers := fs.Bool("close-leftovers", false, "close a position found open on a test account at the start and go on; without it a leftover fails the run and nothing is closed")
	exchanges := fs.String("exchanges", strings.Join(e2eprivate.DefaultSpec().Venues, ","), "venues of the run")
	deadline := fs.Duration("deadline", 0, "how long the suites may take; 0 allows for the suites chosen. The cleanup runs after it")
	minFree := fs.Int("min-free-usdt", e2eprivate.DefaultSpec().MinFreeUSD, "free USDT each derivatives wallet needs to start; the balance is never printed")
	o := options{}
	fs.StringVar(&o.binDir, "bin-dir", "bin/e2e-private-bin", "directory with the five service binaries")
	fs.StringVar(&o.configPath, "config", "configs/config.yaml", "gembo config.yaml; its ci caps are the ones the run is held to")
	fs.StringVar(&o.redisServer, "redis-server", "redis-server", "redis-server executable")
	fs.StringVar(&o.postgresURL, "postgres-url", "", "a Postgres server the run may create and drop a database on; empty starts a server of its own")
	fs.StringVar(&o.postgresBin, "postgres-bin", "", "directory with initdb and postgres, for a server of its own; empty looks them up on PATH")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "e2e-private: unexpected argument %q\n", fs.Arg(0))
		return options{}, errors.New("unexpected argument")
	}

	spec := e2eprivate.DefaultSpec()
	var err error
	if spec.Suites, err = e2eprivate.ParseSuites(*suites); err != nil {
		_, _ = fmt.Fprintf(stderr, "e2e-private: %v\n", err)
		return options{}, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "suites" {
			spec.SuitesNamed = *suites != "all"
		}
	})
	if spec.Pairs, err = e2eprivate.ParsePairs(*pairs); err != nil {
		_, _ = fmt.Fprintf(stderr, "e2e-private: %v\n", err)
		return options{}, err
	}
	spec.Symbol, spec.CloseLeftovers, spec.Deadline, spec.MinFreeUSD = *symbol, *closeLeftovers, *deadline, *minFree
	spec.Venues = nil
	for _, v := range strings.Split(*exchanges, ",") {
		if v = strings.TrimSpace(v); v != "" {
			spec.Venues = append(spec.Venues, v)
		}
	}
	if err := spec.Validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "e2e-private: %v\n", err)
		return options{}, err
	}
	o.spec = spec
	return o, nil
}

// run starts the stack, stores the test accounts' keys through the API, and runs
// the suites.
func run(ctx context.Context, o options, getenv func(string) string, out io.Writer) (e2eprivate.Report, error) {
	venues, err := e2eprivate.NewAccountVenues(o.spec.Venues, getenv, e2eprivate.OpenAccount)
	if err != nil {
		return e2eprivate.Report{}, err
	}
	readers, err := depthReaders(o.spec.Venues)
	if err != nil {
		return e2eprivate.Report{}, err
	}

	stack, err := e2eprivate.StartStack(ctx, e2eprivate.StackConfig{
		BinDir: o.binDir, ConfigPath: o.configPath, Exchanges: o.spec.Venues,
		RedisServer: o.redisServer, PostgresURL: o.postgresURL, PostgresBin: o.postgresBin,
	})
	if err != nil {
		return e2eprivate.Report{}, err
	}
	defer stack.Stop()

	api := e2eprivate.NewHTTPAPI(stack.APIURL)
	if err := api.SignIn(ctx, stack.Email, stack.Password); err != nil {
		return e2eprivate.Report{}, fmt.Errorf("%w\n%s", err, stack.LogTail(15))
	}
	for _, cred := range venues.Credentials() {
		if err := api.AddCredential(ctx, cred); err != nil {
			return e2eprivate.Report{}, err
		}
	}
	// Orders can be sent from the moment position-manager is up.
	if err := stack.StartOrderServices(); err != nil {
		return e2eprivate.Report{}, err
	}

	env := e2eprivate.Env{
		API: api, Venues: venues, Market: e2eprivate.NewPublicData(api, readers), Stack: stack,
		Commit: commit, Out: out,
		LogTail: func() string { return stack.LogTail(25) },
	}
	return e2eprivate.Run(ctx, env, o.spec), nil
}

// depthReaders builds the public adapters that read order books.
func depthReaders(venues []string) (map[string]base.DepthReader, error) {
	logger := slog.New(slog.DiscardHandler)
	out := map[string]base.DepthReader{}
	for _, v := range venues {
		switch v {
		case "bybit":
			out[v] = bybitex.New(logger)
		case "binance":
			out[v] = binanceex.New(logger)
		case "okx":
			out[v] = okxex.New(logger)
		default:
			return nil, fmt.Errorf("no order book reader for %s", v)
		}
	}
	return out, nil
}
