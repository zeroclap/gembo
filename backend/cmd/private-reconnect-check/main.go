// Command private-reconnect-check runs the position feed of each CI test account
// on the venue's private stream, cuts its connections five times, and checks
// that the stream's session is replaced, a socket opens again and the REST floor
// goes on reading (issue #68). Built with the race detector, it also checks CCXT
// for the data races that crashed the collector (issue #42).
//
// It reads and sends nothing but what the feed does: positions are watched and
// listed, and no order, margin or leverage call can be made, since the adapters
// are built without an order guard. It prints counts and times, never what an
// account holds. Run it with `make private-reconnect-check` or on the private CI
// job, only when the owner says so; see README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/egressip"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/outagecheck"
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
)

const (
	defaultExchanges = "bybit,binance,okx,aster,hyperliquid,whitebit"
	// settleAfter is how long after the last outage a stream is given to recover,
	// and what the run then watches for: a stream that is still replacing
	// sessions after it is not recovering.
	defaultSettle = 30 * time.Second
)

type config struct {
	exchanges []string
	// warmup is the time the sessions have to open and the first REST read to
	// complete, before the baseline.
	warmup time.Duration
	// baseline is how long the stream is watched with nothing wrong.
	baseline time.Duration
	// outage is the length of each outage, and schedule says when they begin.
	outage   time.Duration
	schedule []time.Duration
	// settle is how long after the last outage ends the stream is given to
	// recover; recovery is how long after it ends the run lasts.
	settle, recovery time.Duration
	// floor is the time between REST reads of the positions.
	floor   time.Duration
	raceLog string // GORACE log_path, empty if unset
	verbose bool

	// The egress check, which the private CI job asks for with -expect-ip like it
	// does of every private image: expectIP is nil when it is not asked for.
	expectIP net.IP
	ipURL    string
	ipWait   time.Duration // how long to wait for expectIP
}

// env is what the run takes from outside, so that a test can replace it.
type env struct {
	getenv func(string) string
	// open builds the adapter of a credential. It is built without an order
	// guard, so it sends nothing.
	open func(*slog.Logger, domain.ExchangeCredential) (base.PrivateExchange, error)
	// outage cuts every connection, refuses new ones for the time given and
	// returns how many it cut.
	outage func(time.Duration) int
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv))
}

func realMain(args []string, getenv func(string) string) int {
	cfg, err := parseFlags(args, getenv, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	}

	// What is printed goes to the stdout this process started with. CCXT and the
	// libraries under it print through the standard streams, and an error line can
	// carry account data: they are discarded unless asked for.
	out := os.Stdout
	logger := slog.New(slog.DiscardHandler)
	if cfg.verbose {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	} else if err := silence(); err != nil {
		report(os.Stderr, "private-reconnect-check: %v\n", err)
		return 2
	}

	// Before any request: Go reads the proxy variables once.
	proxy, err := outagecheck.StartProxy()
	if err != nil {
		report(out, "private-reconnect-check: FAIL: start proxy: %v\n", err)
		return 1
	}
	defer proxy.Close()
	if err := proxy.Route(); err != nil {
		report(out, "private-reconnect-check: FAIL: %v\n", err)
		return 1
	}

	failures := run(context.Background(), cfg, env{
		getenv: getenv,
		open: func(l *slog.Logger, c domain.ExchangeCredential) (base.PrivateExchange, error) {
			return exchanges.NewPrivateExchangeFromCredential(l, c, nil)
		},
		outage: proxy.Outage,
	}, logger, out)
	failures = append(failures, raceFailures(cfg.raceLog, os.Getpid(), out)...)

	if len(failures) > 0 {
		slices.Sort(failures)
		report(out, "private-reconnect-check: FAIL: %s\n", strings.Join(failures, "; "))
		return 1
	}
	report(out, "private-reconnect-check: PASS\n")
	return 0
}

func parseFlags(args []string, getenv func(string) string, errOut io.Writer) (config, error) {
	cfg := config{schedule: outagecheck.Schedule}
	var list, expectIP string
	fs := flag.NewFlagSet("private-reconnect-check", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&list, "exchanges", defaultExchanges, "comma-separated venues")
	fs.DurationVar(&cfg.warmup, "warmup", 30*time.Second, "time for the sessions to open before the baseline")
	fs.DurationVar(&cfg.baseline, "baseline", 30*time.Second, "time the stream is watched with nothing wrong")
	fs.DurationVar(&cfg.outage, "outage", 5*time.Second, "length of each outage")
	fs.DurationVar(&cfg.settle, "settle", defaultSettle, "time after the last outage ends in which the stream must have recovered")
	fs.DurationVar(&cfg.recovery, "recovery", 2*defaultSettle, "time after the last outage ends at which the run stops")
	fs.DurationVar(&cfg.floor, "floor", positionfeed.DefaultFloorInterval, "time between REST reads of the positions")
	fs.BoolVar(&cfg.verbose, "verbose", false, "log warnings to stderr; they can carry what a venue said")
	fs.StringVar(&expectIP, "expect-ip", "", "public IP the requests must leave from, checked before any key is used; without the flag it is not checked")
	fs.StringVar(&cfg.ipURL, "ip-url", egressip.DefaultURL, "URL that answers with the caller's public IP as plain text")
	fs.DurationVar(&cfg.ipWait, "ip-wait", egressip.DefaultWait, "how long to keep asking for the -expect-ip address")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	fail := func(format string, a ...any) (config, error) {
		err := fmt.Errorf(format, a...)
		report(errOut, "private-reconnect-check: %v\n", err)
		return config{}, err
	}
	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	for _, id := range strings.Split(list, ",") {
		id = strings.TrimSpace(id)
		if !ciaccounts.Known(id) {
			return fail("unknown venue %q in -exchanges", id)
		}
		cfg.exchanges = append(cfg.exchanges, id)
	}
	var err error
	if cfg.exchanges, err = ciaccounts.Narrow(cfg.exchanges, getenv(ciaccounts.OnlyEnv)); err != nil {
		return fail("%v", err)
	}
	if cfg.settle > cfg.recovery {
		return fail("-settle %s is longer than -recovery %s", cfg.settle, cfg.recovery)
	}
	// An empty value must not switch the check off: it is what a job sends when
	// the address it was meant to carry is missing.
	checkIP := false
	fs.Visit(func(f *flag.Flag) { checkIP = checkIP || f.Name == "expect-ip" })
	if checkIP {
		ip, err := egressip.Parse(expectIP)
		if err != nil {
			return fail("%v", err)
		}
		cfg.expectIP = ip
	}
	cfg.raceLog = outagecheck.GoraceLogPath(getenv("GORACE"))
	return cfg, nil
}

// silence discards what the libraries print to the standard streams.
func silence() error {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open null device: %w", err)
	}
	os.Stdout, os.Stderr = null, null
	// This also redirects the log package.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	return nil
}

// report writes a line of the result. A failed write to the terminal has nowhere
// better to be reported.
func report(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, format, args...)
}

// probe is one venue's feed and what it has delivered.
type probe struct {
	id   string
	feed *positionfeed.Feed

	mu     sync.Mutex
	phase  phase
	stream map[phase]int // stream messages by phase
	failed bool
}

type phase int

const (
	warming  phase = iota // not counted
	baseline              // nothing wrong
	outages               // not counted
	after                 // after the last outage ended
)

func (p *probe) setPhase(ph phase) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phase = ph
}

func (p *probe) emit(_ context.Context, u positionfeed.Update) {
	if u.Source != positionfeed.SourceStream {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stream[p.phase]++
}

func (p *probe) messages(ph phase) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stream[ph]
}

// run watches every venue's positions through the outages and returns what
// failed, having written what each venue's stream did.
func run(ctx context.Context, cfg config, e env, logger *slog.Logger, out io.Writer) []string {
	if cfg.expectIP != nil {
		// Before any key is used, as in private-smoke.
		if err := checkAddress(ctx, cfg); err != nil {
			report(out, "egress_ip fail\n")
			return []string{"the requests do not leave from the -expect-ip address, so no key was used"}
		}
		report(out, "egress_ip ok\n")
	}

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	var failures []string
	probes := make(map[string]*probe, len(cfg.exchanges))
	for _, id := range cfg.exchanges {
		cred, complete := ciaccounts.Credential(id, e.getenv)
		if !complete {
			failures = append(failures, id+": the CI test account's key is not in the environment")
			continue
		}
		vlogger := logger.With("venue", id)
		ex, err := e.open(vlogger, cred)
		if err != nil {
			failures = append(failures, id+": the adapter could not be built")
			vlogger.Warn("build adapter", "error", err)
			continue
		}
		p := &probe{
			id:     id,
			feed:   positionfeed.New(ex, vlogger, positionfeed.Config{FloorInterval: cfg.floor}),
			stream: make(map[phase]int),
		}
		probes[id] = p
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.feed.Run(ctx, p.emit); err != nil && ctx.Err() == nil {
				// The feed only stops on its own when its stream cannot be started.
				vlogger.Warn("position feed stopped", "error", err)
				p.mu.Lock()
				p.failed = true
				p.mu.Unlock()
			}
		}()
	}
	if len(probes) == 0 {
		return failures
	}
	each := func(fn func(*probe)) {
		for _, id := range cfg.exchanges {
			if p := probes[id]; p != nil {
				fn(p)
			}
		}
	}
	snapshot := func() map[string]positionfeed.State {
		states := make(map[string]positionfeed.State, len(probes))
		each(func(p *probe) { states[p.id] = p.feed.State() })
		return states
	}

	time.Sleep(cfg.warmup)
	each(func(p *probe) { p.setPhase(baseline) })
	time.Sleep(cfg.baseline)
	before := snapshot()
	each(func(p *probe) { p.setPhase(outages) })
	goroutines := runtime.NumGoroutine()

	first := time.Now()
	cut := 0
	for _, offset := range cfg.schedule {
		time.Sleep(time.Until(first.Add(offset)))
		closed := e.outage(cfg.outage)
		cut += closed
		report(out, "t=%.0fs outage for %s: closed %d connections\n", offset.Seconds(), cfg.outage, closed)
	}
	outageEnd := time.Now().Add(cfg.outage)
	time.Sleep(cfg.outage)
	each(func(p *probe) { p.setPhase(after) })
	time.Sleep(cfg.settle)
	settled := snapshot()
	time.Sleep(max(cfg.recovery-cfg.settle, 0))
	final := snapshot()

	if cut == 0 {
		failures = append(failures, "no connection went through the proxy, so nothing was cut")
	}
	each(func(p *probe) {
		p.mu.Lock()
		failed := p.failed
		p.mu.Unlock()
		o := observation{
			Before: before[p.id], Settled: settled[p.id], After: final[p.id],
			OutageEnd:       outageEnd,
			BaselineStream:  p.messages(baseline),
			RecoveredStream: p.messages(after),
			StartFailed:     failed,
		}
		v := judge(o)
		if !failed {
			for _, line := range strings.Split(o.summary(), "\n") {
				report(out, "%s: %s\n", p.id, line)
			}
		}
		for _, n := range v.notices {
			report(out, "%s: notice: %s\n", p.id, n)
		}
		for _, f := range v.failures {
			failures = append(failures, p.id+": "+f)
		}
	})
	report(out, "goroutines: %d before the outages, %d after recovery\n", goroutines, runtime.NumGoroutine())
	return failures
}

// checkAddress waits until this process is seen at cfg.expectIP.
func checkAddress(ctx context.Context, cfg config) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.ipWait)
	defer cancel()
	// The request goes through the proxy like any other. Its connection is closed
	// afterwards, so that the first outage does not count it among the venues'.
	defer http.DefaultClient.CloseIdleConnections()
	return egressip.Wait(ctx, egressip.Check{URL: cfg.ipURL, Want: cfg.expectIP})
}

// raceFailures says what the race detector found, as reconnect-check judges it:
// a report on CCXT's market loading or reconnect backoff, or on a racing access
// in this repository, fails the run, and other reports are listed.
func raceFailures(logPath string, pid int, out io.Writer) []string {
	switch {
	case !outagecheck.RaceEnabled:
		report(out, "races: not checked, built without -race\n")
		return nil
	case logPath == "":
		return []string{"GORACE has no log_path, so race reports cannot be judged"}
	}
	reports, err := outagecheck.ReadRaceLog(logPath, pid)
	if err != nil {
		return []string{fmt.Sprintf("read race log: %v", err)}
	}
	summary := outagecheck.SummarizeRaces(reports)
	report(out, "%s", summary)
	if summary.Guarded > 0 {
		return []string{fmt.Sprintf("%d race reports on market loading, reconnect backoff or this repository's code", summary.Guarded)}
	}
	return nil
}
