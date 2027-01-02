// e2e-private runs the whole path an operator uses on the CI test accounts, with
// real orders (issue #74): it starts Redis, Postgres, both collectors, the API,
// the worker and position-manager under the ci profile, picks the cheapest markets
// that pass the owner's rules, opens and closes positions with the gembo CLI
// (issue #119), and checks what gembo prints against what each venue says.
// Whatever happens, it ends with every account flat. See README.md.
//
// It needs the keys of the test accounts in the environment (the ones
// private-smoke reads) and nothing else. It prints no key, no account ID and no
// balance.
//
// The private CI job (infra/ci-private) runs it with -expect-ip, which is checked
// before any key is used, and gives it the run flags suites, pairs, symbol and
// close-leftovers as E2E_PRIVATE_* variables, so that it never has to replace the
// job's own arguments, which carry the address check.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/egressip"
	asterex "github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	binanceex "github.com/zeroclap/gembo/internal/exchanges/binance"
	bybitex "github.com/zeroclap/gembo/internal/exchanges/bybit"
	hyperliquidex "github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	okxex "github.com/zeroclap/gembo/internal/exchanges/okx"
	whitebitex "github.com/zeroclap/gembo/internal/exchanges/whitebit"
)

// commit is set at build time (-X main.commit=...).
var commit = "unknown"

const (
	exitPass  = 0
	exitFail  = 1
	exitUsage = 2
)

// The variables that give -suites, -pairs, -symbol and -close-leftovers their
// default. A flag on the command line wins; an unset or blank variable changes
// nothing. The private CI job is started with these, one execution at a time, so
// that its own arguments, which carry -expect-ip, stay as they were set.
const (
	envSuites         = "E2E_PRIVATE_SUITES"
	envPairs          = "E2E_PRIVATE_PAIRS"
	envSymbol         = "E2E_PRIVATE_SYMBOL"
	envCloseLeftovers = "E2E_PRIVATE_CLOSE_LEFTOVERS"
)

// options are what the flags say besides the spec.
type options struct {
	spec        e2eprivate.Spec
	binDir      string
	configPath  string
	redisServer string
	postgresURL string
	postgresBin string

	// The egress check: expectIP is nil when it is not asked for.
	expectIP  net.IP
	ipURL     string
	ipWait    time.Duration // how long to wait for expectIP
	ipAttempt time.Duration // limit for one request to ipURL; 0 is the default
	ipPause   time.Duration // first pause between requests; 0 is the default
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv, os.Stdout, os.Stderr, run))
}

// runner carries a run out; a test replaces it.
type runner func(ctx context.Context, o options, getenv func(string) string, out io.Writer) (e2eprivate.Report, error)

// realMain is main with its dependencies.
func realMain(args []string, getenv func(string) string, stdout, stderr io.Writer, do runner) int {
	o, err := parseFlags(args, getenv, stderr)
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

// parseFlags reads the command line. getenv gives the defaults of the run flags
// (see envSuites); it may be nil.
func parseFlags(args []string, getenv func(string) string, stderr io.Writer) (options, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	usage := func(format string, a ...any) (options, error) {
		err := fmt.Errorf(format, a...)
		_, _ = fmt.Fprintf(stderr, "e2e-private: %v\n", err)
		return options{}, err
	}
	// A blank variable counts as unset.
	env := func(name, def string) (value string, set bool) {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v, true
		}
		return def, false
	}
	suitesDefault, suitesFromEnv := env(envSuites, "all")
	pairsDefault, _ := env(envPairs, string(e2eprivate.PairsAll))
	symbolDefault, _ := env(envSymbol, "")
	closeDefault := false
	if v, set := env(envCloseLeftovers, ""); set {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return usage("%s must be true or false, not %q", envCloseLeftovers, v)
		}
		closeDefault = b
	}

	fs := flag.NewFlagSet("e2e-private", flag.ContinueOnError)
	fs.SetOutput(stderr)
	suites := fs.String("suites", suitesDefault, "suites to run, separated by commas: "+strings.Join(e2eprivate.AllSuites, ", ")+", or all (which leaves out topup and margin_close). A suite named here must run: one that cannot is a failure. Default: $"+envSuites+", else all")
	pairs := fs.String("pairs", pairsDefault, "pairs of venues the two-venue suites cover: all, cover (two pairs that together trade every venue) or one (the cheapest). Default: $"+envPairs+", else all")
	symbol := fs.String("symbol", symbolDefault, "restrict the selection to one market, to repeat a run; it must still pass the rules. Default: $"+envSymbol)
	closeLeftovers := fs.Bool("close-leftovers", closeDefault, "close a position found open on a test account at the start and go on; without it a leftover fails the run and nothing is closed. Default: $"+envCloseLeftovers+", else false")
	exchanges := fs.String("exchanges", strings.Join(e2eprivate.DefaultSpec().Venues, ","), "venues of the run")
	deadline := fs.Duration("deadline", 0, "how long the suites may take; 0 allows for the suites chosen. The cleanup runs after it")
	minFree := fs.Int("min-free-usdt", e2eprivate.DefaultSpec().MinFreeUSD, "free USDT each derivatives wallet needs to start; the balance is never printed")
	o := options{}
	fs.StringVar(&o.binDir, "bin-dir", "bin/e2e-private-bin", "directory with the service binaries, admin-api, gembo and gembo-admin")
	fs.StringVar(&o.configPath, "config", "configs/config.yaml", "gembo config.yaml; its ci caps are the ones the run is held to")
	fs.StringVar(&o.redisServer, "redis-server", "redis-server", "redis-server executable")
	fs.StringVar(&o.postgresURL, "postgres-url", "", "a Postgres server the run may create and drop a database on; empty starts a server of its own")
	fs.StringVar(&o.postgresBin, "postgres-bin", "", "directory with initdb and postgres, for a server of its own; empty looks them up on PATH")
	expectIP := fs.String("expect-ip", "", "public IP the requests must leave from, checked before any key is used; without the flag it is not checked")
	fs.StringVar(&o.ipURL, "ip-url", egressip.DefaultURL, "URL that answers with the caller's public IP as plain text")
	fs.DurationVar(&o.ipWait, "ip-wait", egressip.DefaultWait, "how long to keep asking for the -expect-ip address")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "e2e-private: unexpected argument %q\n", fs.Arg(0))
		return options{}, errors.New("unexpected argument")
	}

	// An empty -expect-ip must not switch the check off: it is what a job sends
	// when the address it was meant to carry is missing.
	checkIP := false
	fs.Visit(func(f *flag.Flag) { checkIP = checkIP || f.Name == "expect-ip" })
	if checkIP {
		ip, err := egressip.Parse(*expectIP)
		if err != nil {
			return usage("%v", err)
		}
		o.expectIP = ip
	}

	spec := e2eprivate.DefaultSpec()
	var err error
	if spec.Suites, err = e2eprivate.ParseSuites(*suites); err != nil {
		return usage("%v", err)
	}
	// Suites count as named when the flag or the variable gave them, and are not
	// "all".
	named := suitesFromEnv
	fs.Visit(func(f *flag.Flag) { named = named || f.Name == "suites" })
	spec.SuitesNamed = named && *suites != "all"
	if spec.Pairs, err = e2eprivate.ParsePairs(*pairs); err != nil {
		return usage("%v", err)
	}
	spec.Symbol, spec.CloseLeftovers, spec.Deadline, spec.MinFreeUSD = *symbol, *closeLeftovers, *deadline, *minFree
	spec.Venues = nil
	for _, v := range strings.Split(*exchanges, ",") {
		if v = strings.TrimSpace(v); v != "" {
			spec.Venues = append(spec.Venues, v)
		}
	}
	if spec.Venues, err = ciaccounts.Narrow(spec.Venues, getenv(ciaccounts.OnlyEnv)); err != nil {
		return usage("%v", err)
	}
	if err := spec.Validate(); err != nil {
		return usage("%v", err)
	}
	o.spec = spec
	return o, nil
}

// run checks the address, starts the stack, signs in and stores the test
// accounts' keys with the gembo beside the services, and runs the suites.
func run(ctx context.Context, o options, getenv func(string) string, out io.Writer) (e2eprivate.Report, error) {
	// First of all, so that no key is read from an address nobody expects.
	if o.expectIP != nil {
		if err := checkEgress(ctx, o); err != nil {
			_, _ = fmt.Fprintln(out, "egress_ip fail")
			return e2eprivate.Report{}, fmt.Errorf("egress check: %w; no key was used", err)
		}
		_, _ = fmt.Fprintln(out, "egress_ip ok")
	}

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
		AdminAPI: true,
	})
	if err != nil {
		return e2eprivate.Report{}, err
	}
	defer stack.Stop()

	gembo, api := stack.Gembo(), e2eprivate.NewHTTPAPI(stack.APIURL)
	api.UseAdminAPI(stack.AdminURL)
	if err := e2eprivate.SetUp(ctx, gembo, api, stack.Email, stack.Password, venues.Credentials()); err != nil {
		return e2eprivate.Report{}, fmt.Errorf("%w\n%s", err, stack.LogTail(15))
	}
	// Orders can be sent from the moment position-manager is up.
	if err := stack.StartOrderServices(); err != nil {
		return e2eprivate.Report{}, err
	}

	env := e2eprivate.Env{
		Gembo: gembo, API: api, Venues: venues, Market: e2eprivate.NewPublicData(gembo, readers), Stack: stack,
		Commit: commit, Out: out, ExecutionLog: stack.ExecutionLog,
		LogTail: func() string { return stack.LogTail(25) },
	}
	return e2eprivate.Run(ctx, env, o.spec), nil
}

// checkEgress waits for this process to be seen at the expected address, for at
// most o.ipWait.
func checkEgress(ctx context.Context, o options) error {
	ctx, cancel := context.WithTimeout(ctx, o.ipWait)
	defer cancel()
	return egressip.Wait(ctx, egressip.Check{URL: o.ipURL, Want: o.expectIP, Attempt: o.ipAttempt, Pause: o.ipPause})
}

// depthReaders builds the public adapters that read order books.
func depthReaders(venues []string) (map[string]base.DepthReader, error) {
	logger := slog.New(slog.DiscardHandler)
	out := map[string]base.DepthReader{}
	for _, v := range venues {
		switch v {
		case "aster":
			out[v] = asterex.New(logger)
		case "bybit":
			out[v] = bybitex.New(logger)
		case "binance":
			out[v] = binanceex.New(logger)
		case "hyperliquid":
			out[v] = hyperliquidex.New(logger)
		case "okx":
			out[v] = okxex.New(logger)
		case "whitebit":
			out[v] = whitebitex.New(logger)
		default:
			return nil, fmt.Errorf("no order book reader for %s", v)
		}
	}
	return out, nil
}
