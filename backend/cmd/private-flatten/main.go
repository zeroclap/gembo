// private-flatten closes every position the CI test accounts hold, with the key
// CI keeps for each venue and nothing else: no database, no Redis, no
// position-manager (issue #74). See README.md.
//
// Every order it sends is a reduce-only close through a close-only order guard,
// which cannot open or increase exposure. It prints only the venue, a count and
// ok or fail.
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
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/egressip"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	defaultExchanges = "bybit,binance,okx,aster,hyperliquid,whitebit"
	// defaultTimeout bounds the work on one account: reading it, the closes, and
	// the wait for the venue to show it flat.
	defaultTimeout = 2 * time.Minute
)

type options struct {
	exchanges []string
	timeout   time.Duration

	// The egress check, which the private CI job asks for with -expect-ip like it
	// does of every private image: expectIP is nil when it is not asked for.
	expectIP  net.IP
	ipURL     string
	ipWait    time.Duration // how long to wait for expectIP
	ipAttempt time.Duration // limit for one request to ipURL; 0 is the default
	ipPause   time.Duration // first pause between requests; 0 is the default
}

type opener func(domain.ExchangeCredential) (accountflat.Venue, error)

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv, openAdapter))
}

// realMain is main with its dependencies, so that a test can run it.
func realMain(args []string, getenv func(string) string, open opener) int {
	opts, err := parseFlags(args, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	}
	if opts.exchanges, err = ciaccounts.Narrow(opts.exchanges, getenv(ciaccounts.OnlyEnv)); err != nil {
		fmt.Fprintf(os.Stderr, "private-flatten: %v\n", err)
		return 2
	}
	out := os.Stdout
	if err := silence(); err != nil {
		fmt.Fprintf(os.Stderr, "private-flatten: %v\n", err)
		return 2
	}
	if !run(context.Background(), opts, getenv, open, out) {
		return 1
	}
	return 0
}

func parseFlags(args []string, errOut io.Writer) (options, error) {
	var (
		o              options
		list, expectIP string
	)
	fs := flag.NewFlagSet("private-flatten", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&list, "exchanges", defaultExchanges, "comma-separated venues to flatten")
	fs.DurationVar(&o.timeout, "timeout", defaultTimeout, "time limit for each account")
	fs.StringVar(&expectIP, "expect-ip", "", "public IP the requests must leave from, checked before any key is used; without the flag it is not checked")
	fs.StringVar(&o.ipURL, "ip-url", egressip.DefaultURL, "URL that answers with the caller's public IP as plain text")
	fs.DurationVar(&o.ipWait, "ip-wait", egressip.DefaultWait, "how long to keep asking for the -expect-ip address")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	fail := func(format string, a ...any) (options, error) {
		err := fmt.Errorf(format, a...)
		_, _ = fmt.Fprintf(errOut, "private-flatten: %v\n", err)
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

	// An empty value must not switch the check off: it is what a job sends when
	// the address it was meant to carry is missing.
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

// silence discards everything but what run writes to the stdout it was given:
// CCXT and the libraries under it print through these, and an error can carry
// account data.
func silence() error {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open null device: %w", err)
	}
	os.Stdout, os.Stderr = null, null
	slog.SetDefault(slog.New(slog.DiscardHandler))
	return nil
}

// openAdapter builds the adapter the way Gembo's services do, behind a
// close-only guard: it can send a reduce-only close and nothing else.
func openAdapter(cred domain.ExchangeCredential) (accountflat.Venue, error) {
	return exchanges.NewPrivateExchangeFromCredential(
		slog.New(slog.DiscardHandler), cred, orderguard.NewCloseOnly(config.EnvCI))
}

// run flattens each account and prints two lines for it. It reports whether
// every account ended flat. A line never holds anything but the venue, a count
// and ok or fail.
func run(ctx context.Context, o options, getenv func(string) string, open opener, out io.Writer) bool {
	if o.expectIP != nil {
		// Before any key is used, as in private-smoke.
		wait, cancel := context.WithTimeout(ctx, o.ipWait)
		err := egressip.Wait(wait, egressip.Check{URL: o.ipURL, Want: o.expectIP, Attempt: o.ipAttempt, Pause: o.ipPause})
		cancel()
		if err != nil {
			_, _ = fmt.Fprintln(out, "egress_ip fail")
			return false
		}
		_, _ = fmt.Fprintln(out, "egress_ip ok")
	}

	passed := true
	for _, id := range o.exchanges {
		cred, complete := ciaccounts.Credential(id, getenv)
		if !complete {
			_, _ = fmt.Fprintf(out, "%s credentials fail\n", id)
			passed = false
			continue
		}
		res, err := flattenOne(ctx, o.timeout, cred, open)
		if err != nil {
			_, _ = fmt.Fprintf(out, "%s flat fail\n", id)
			passed = false
			continue
		}
		_, _ = fmt.Fprintf(out, "%s found %d\n", id, res.Found)
		verdict := "ok"
		if !res.Flat() {
			verdict, passed = "fail", false
		}
		_, _ = fmt.Fprintf(out, "%s flat %s\n", id, verdict)
	}
	return passed
}

// flattenOne has its own adapter and time limit: a read that overran is still
// running, and a CCXT instance is not safe to share with it.
func flattenOne(ctx context.Context, timeout time.Duration, cred domain.ExchangeCredential, open opener) (res accountflat.Result, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type outcome struct {
		res accountflat.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- outcome{err: errors.New("panic")}
			}
		}()
		v, err := open(cred)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		done <- outcome{res: accountflat.Flatten(ctx, v, accountflat.Options{})}
	}()
	select {
	case o := <-done:
		return o.res, o.err
	case <-ctx.Done():
		return accountflat.Result{}, ctx.Err()
	}
}
