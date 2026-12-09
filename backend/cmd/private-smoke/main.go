// private-smoke reads each venue's balance, one position, the trade list and the
// ledger with the key CI keeps for it, and prints only ok or fail (issues #72,
// #70). See README.md.
//
// It cannot place, change or cancel anything: reader holds the only calls it
// can make on an adapter.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	defaultExchanges = "bybit,binance,okx"
	defaultSymbol    = "BTC/USDT:USDT"
	defaultTimeout   = time.Minute
	// tradesSince is how far back the trade list is asked for.
	tradesSince  = 24 * time.Hour
	defaultIPURL = "https://ifconfig.co/ip"

	// A Cloud Run job whose traffic goes through a VPC network can start a
	// minute or more before it can reach anything, so the egress check waits.
	defaultIPWait = 3 * time.Minute
	// defaultIPAttempt bounds one request, so that a connection that hangs
	// does not use up the wait.
	defaultIPAttempt = 10 * time.Second
	// The pause between attempts grows from the first value to the last, so
	// that the IP service is not hammered.
	defaultIPPause = time.Second
	maxIPPause     = 15 * time.Second
)

// keyVars names the environment variables that hold one venue's key.
type keyVars struct {
	apiKey, apiSecret, passphrase string
}

// venueKeys lists the venues that can be checked. The values come from the
// job's secrets; no file is read.
var venueKeys = map[string]keyVars{
	"bybit":   {apiKey: "CI_BYBIT_API_KEY", apiSecret: "CI_BYBIT_API_SECRET"},
	"binance": {apiKey: "CI_BINANCE_API_KEY", apiSecret: "CI_BINANCE_API_SECRET"},
	"okx":     {apiKey: "CI_OKX_API_KEY", apiSecret: "CI_OKX_API_SECRET", passphrase: "CI_OKX_API_PASSPHRASE"},
}

// reader is all that the check uses of an adapter.
type reader interface {
	FetchBalance(ctx context.Context) ([]base.Balance, error)
	FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error)
	FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error)
	FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error)
}

type opener func(domain.ExchangeCredential) (reader, error)

type options struct {
	exchanges []string
	symbol    string
	timeout   time.Duration
	expectIP  net.IP // nil skips the egress check
	ipURL     string
	ipWait    time.Duration // how long to wait for expectIP
	ipAttempt time.Duration // time limit for one request to ipURL
	ipPause   time.Duration // pause after the first request that fails
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv, openAdapter))
}

// realMain is main with its dependencies, so that a test can run it as a
// process.
func realMain(args []string, getenv func(string) string, open opener) int {
	opts, err := parseFlags(args, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	}

	out := os.Stdout
	if err := silence(); err != nil {
		fmt.Fprintf(os.Stderr, "private-smoke: %v\n", err)
		return 2
	}
	if !run(context.Background(), opts, getenv, open, out) {
		return 1
	}
	return 0
}

// parseFlags reads the command line, writing any complaint to errOut.
func parseFlags(args []string, errOut io.Writer) (options, error) {
	var (
		o              = options{ipAttempt: defaultIPAttempt, ipPause: defaultIPPause}
		list, expectIP string
	)
	fs := flag.NewFlagSet("private-smoke", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&list, "exchanges", defaultExchanges, "comma-separated venues to check")
	fs.StringVar(&o.symbol, "symbol", defaultSymbol, "market whose position and trades are read")
	fs.DurationVar(&o.timeout, "timeout", defaultTimeout, "time limit for each check")
	fs.StringVar(&expectIP, "expect-ip", "", "public IP the requests must leave from; without the flag it is not checked")
	fs.StringVar(&o.ipURL, "ip-url", defaultIPURL, "URL that answers with the caller's public IP as plain text")
	fs.DurationVar(&o.ipWait, "ip-wait", defaultIPWait, "how long to keep asking for the -expect-ip address")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}

	fail := func(format string, a ...any) (options, error) {
		err := fmt.Errorf(format, a...)
		_, _ = fmt.Fprintf(errOut, "private-smoke: %v\n", err)
		return options{}, err
	}
	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	for _, id := range strings.Split(list, ",") {
		id = strings.TrimSpace(id)
		if _, known := venueKeys[id]; !known {
			return fail("unknown venue %q in -exchanges", id)
		}
		o.exchanges = append(o.exchanges, id)
	}

	// An empty value must not switch the check off: it is what a job sends
	// when the address it was meant to carry is missing.
	checkIP := false
	fs.Visit(func(f *flag.Flag) { checkIP = checkIP || f.Name == "expect-ip" })
	if checkIP {
		if o.expectIP = net.ParseIP(expectIP); o.expectIP == nil {
			return fail("-expect-ip %q is not an IP address", expectIP)
		}
	}
	return o, nil
}

// silence discards everything but what run writes to the stdout it was given.
// CCXT and the libraries under it print through these, and an error or a debug
// line can carry account data.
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

// openAdapter builds the adapter the way Gembo's services do. It has no order
// guard, so it sends nothing.
func openAdapter(cred domain.ExchangeCredential) (reader, error) {
	return exchanges.NewPrivateExchangeFromCredential(slog.New(slog.DiscardHandler), cred, nil)
}

// run prints one line per check and reports whether every line said ok. A line
// never holds anything but the venue, the check and ok or fail.
func run(ctx context.Context, o options, getenv func(string) string, open opener, out io.Writer) bool {
	passed := true
	report := func(check string, ok bool) {
		verdict := "ok"
		if !ok {
			verdict, passed = "fail", false
		}
		_, _ = fmt.Fprintf(out, "%s %s\n", check, verdict)
	}

	if o.expectIP != nil {
		ok := succeeds(ctx, o.ipWait, func(ctx context.Context) error {
			return waitForEgressIP(ctx, o)
		})
		report("egress_ip", ok)
		if !ok {
			return false // no key is used from an address nobody expects
		}
	}

	for _, id := range o.exchanges {
		cred, complete := credential(id, getenv)
		if !complete {
			report(id+" credentials", false)
			continue
		}
		// Each check has its own adapter: a read that overran is still running,
		// and CCXT instances are not safe to share with it.
		check := func(name string, read func(context.Context, reader) error) {
			report(id+" "+name, succeeds(ctx, o.timeout, func(ctx context.Context) error {
				r, err := open(cred)
				if err != nil {
					return err
				}
				return read(ctx, r)
			}))
		}
		check("balance", func(ctx context.Context, r reader) error {
			_, err := r.FetchBalance(ctx)
			return err
		})
		check("position", func(ctx context.Context, r reader) error {
			_, err := r.FetchPosition(ctx, o.symbol)
			return err
		})
		check("trades", func(ctx context.Context, r reader) error {
			_, err := r.FetchTrades(ctx, base.TradeQuery{Symbol: o.symbol, Since: time.Now().Add(-tradesSince)})
			return err
		})
		check("ledger", func(ctx context.Context, r reader) error {
			_, err := r.FetchLedger(ctx, base.LedgerQuery{Since: time.Now().Add(-tradesSince)})
			return err
		})
	}
	return passed
}

// credential reads one venue's key, and reports whether every part is there.
func credential(id string, getenv func(string) string) (domain.ExchangeCredential, bool) {
	// A secret stored from `echo` ends in a newline, which no key does.
	read := func(name string) string { return strings.TrimRight(getenv(name), "\r\n") }

	vars := venueKeys[id]
	cred := domain.ExchangeCredential{
		ID:         id,
		ExchangeID: id,
		APIKey:     read(vars.apiKey),
		APISecret:  read(vars.apiSecret),
	}
	complete := cred.APIKey != "" && cred.APISecret != ""
	if vars.passphrase != "" {
		cred.Passphrase = read(vars.passphrase)
		complete = complete && cred.Passphrase != ""
	}
	return cred, complete
}

// succeeds reports whether fn returns without an error or a panic within
// timeout. The adapters do not pass their context on to CCXT, so the limit is
// kept here, and a call that overruns is left behind.
func succeeds(ctx context.Context, timeout time.Duration, fn func(context.Context) error) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan bool, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- false
			}
		}()
		done <- fn(ctx) == nil
	}()
	select {
	case ok := <-done:
		return ok
	case <-ctx.Done():
		return false
	}
}

// waitForEgressIP asks until this process is seen at the expected address, or
// ctx ends. Every other answer is asked again: before the job's network is up,
// neither an error nor another address says what it will be.
func waitForEgressIP(ctx context.Context, o options) error {
	for pause := o.ipPause; ; pause = min(time.Duration(float64(pause)*math.Phi), maxIPPause) {
		attempt, cancel := context.WithTimeout(ctx, o.ipAttempt)
		err := checkEgressIP(attempt, o.ipURL, o.expectIP)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// checkEgressIP fails unless url sees this process at the address want.
func checkEgressIP(ctx context.Context, url string, want net.IP) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build egress IP request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch egress IP: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch egress IP: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return fmt.Errorf("read egress IP: %w", err)
	}
	if !want.Equal(net.ParseIP(strings.TrimSpace(string(body)))) {
		return errors.New("egress IP is not the expected one")
	}
	return nil
}
