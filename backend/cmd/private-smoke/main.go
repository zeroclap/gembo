// private-smoke reads each venue's balance, one position, the trade list and the
// ledger with the key CI keeps for it, and prints only ok or fail (issues #72,
// #70), and what Gembo shows of the account: the key, its wallets, networks,
// addresses and movements (#374). See README.md.
//
// It cannot place, change or cancel anything, nor move money: reader and
// base.AccountReader hold the only calls it can make on an adapter.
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
	"slices"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/egressip"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accountcheck"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
)

const (
	defaultExchanges = "bybit,binance,okx,aster,hyperliquid,whitebit"
	defaultSymbol    = "BTC/USDT:USDT"
	defaultTimeout   = time.Minute
	// tradesSince is how far back the trade list is asked for.
	tradesSince = 24 * time.Hour

	// The egress check is shared with e2e-private: see internal/egressip.
	defaultIPURL     = egressip.DefaultURL
	defaultIPWait    = egressip.DefaultWait
	defaultIPAttempt = egressip.DefaultAttempt
	defaultIPPause   = egressip.DefaultPause
)

// reader is all that the check uses of an adapter.
type reader interface {
	FetchBalance(ctx context.Context) ([]base.Balance, error)
	FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error)
	FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error)
	FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error)
}

type opener func(domain.ExchangeCredential) (reader, error)

type accountOpener func(domain.CredentialKey) (base.AccountReader, error)

type options struct {
	exchanges []string
	symbol    string
	timeout   time.Duration
	expectIP  net.IP // nil skips the egress check
	ipURL     string
	ipWait    time.Duration // how long to wait for expectIP
	ipAttempt time.Duration // time limit for one request to ipURL
	ipPause   time.Duration // pause after the first request that fails
	accounts  accountOpener // nil makes none of the checks of the account
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv, openAdapter, openAccount))
}

// realMain is main with its dependencies, so that a test can run it as a
// process.
func realMain(args []string, getenv func(string) string, open opener, accounts accountOpener) int {
	opts, err := parseFlags(args, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	}
	if opts.exchanges, err = ciaccounts.Narrow(opts.exchanges, getenv(ciaccounts.OnlyEnv)); err != nil {
		fmt.Fprintf(os.Stderr, "private-smoke: %v\n", err)
		return 2
	}

	opts.accounts = accounts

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
		if !ciaccounts.Known(id) {
			return fail("unknown venue %q in -exchanges", id)
		}
		o.exchanges = append(o.exchanges, id)
	}

	// An empty value must not switch the check off: it is what a job sends
	// when the address it was meant to carry is missing.
	checkIP := false
	fs.Visit(func(f *flag.Flag) { checkIP = checkIP || f.Name == "expect-ip" })
	if checkIP {
		ip, err := egressip.Parse(expectIP)
		if err != nil {
			return fail("%v", err)
		}
		o.expectIP = ip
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

// openAccount builds what reads the account, as account-data-collector does.
func openAccount(key domain.CredentialKey) (base.AccountReader, error) {
	return exchanges.NewAccountReader(slog.New(slog.DiscardHandler), key)
}

// run prints one line per check and reports whether every line said ok. A line
// holds the venue, the check and ok or fail, and for a failed read of the account
// also why, in words that hold nothing of the account (accountcheck.Reason).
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
			return egressip.Wait(ctx, egressip.Check{
				URL: o.ipURL, Want: o.expectIP, Attempt: o.ipAttempt, Pause: o.ipPause,
			})
		})
		report("egress_ip", ok)
		if !ok {
			return false // no key is used from an address nobody expects
		}
	}

	for _, id := range o.exchanges {
		cred, complete := ciaccounts.Credential(id, getenv)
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
		if o.accounts == nil || !slices.Contains(venueaccounts.Covered, id) {
			continue
		}
		for _, c := range accountcheck.Checks(id) {
			// Buffered, so that a read left behind does not wait to say why.
			why := make(chan string, 1)
			ok := succeeds(ctx, o.timeout, func(ctx context.Context) error {
				r, err := o.accounts(cred.Key())
				if err == nil {
					err = c.Run(ctx, r)
				}
				if accountcheck.NotServed(err) {
					return nil
				}
				if err != nil {
					why <- accountcheck.Reason(err)
				}
				return err
			})
			if ok {
				report(id+" "+c.Name, true)
				continue
			}
			passed = false
			reason := "it did not finish"
			select {
			case reason = <-why:
			default:
			}
			_, _ = fmt.Fprintf(out, "%s %s fail: %s\n", id, c.Name, reason)
		}
	}
	return passed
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
