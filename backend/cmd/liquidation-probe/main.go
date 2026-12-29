// liquidation-probe forces a real liquidation on a throwaway account and keeps
// what the venue said about it, so that the markers of a forced close (issue
// #221) can be checked against real replies. SENDS REAL ORDERS in every command
// but plan and collect. See README.md.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// maxLegNotionalUSD bounds what each leg is worth, whatever the flags say.
	// The guard enforces it again on every order.
	maxLegNotionalUSD = 10
	// maxLeverageFlag is the most -leverage takes.
	maxLeverageFlag = 75
)

const usage = `usage: liquidation-probe <command> -legs VENUE:SIDE[,VENUE:SIDE] [flags]

  plan     show what would be sent. Public data only, no keys.
  run      open at the venue, wait for the liquidation, save the replies. REAL ORDERS.
  gembo    the same, opened and watched through Gembo (two legs). REAL ORDERS.
  collect  save the replies for trades already made (-since). Reads only.
  close    close what is left of -symbol on each leg's account. REAL ORDERS.

VENUE is aster, bybit, binance, hyperliquid, okx or whitebit; SIDE is long or short.
Keys: LIQ_<VENUE>_API_KEY, LIQ_<VENUE>_API_SECRET, LIQ_OKX_API_PASSPHRASE.
For aster and hyperliquid the key is the main wallet's address and the secret an
API wallet's private key.
`

type legSpec struct {
	Venue string
	Side  domain.PositionSide
}

type options struct {
	command   string
	legs      []legSpec
	symbol    string
	leverage  int
	maxWait   time.Duration
	maxWallet decimal.Decimal
	outDir    string
	since     time.Duration
	config    string
	binDir    string
	pgBin     string
}

func parseLegs(list string) ([]legSpec, error) {
	var legs []legSpec
	seen := map[string]bool{}
	for _, part := range strings.Split(list, ",") {
		venue, side, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok || !ciaccounts.Known(venue) {
			return nil, fmt.Errorf("-legs: %q is not VENUE:SIDE with a venue of aster, bybit, binance, hyperliquid, okx or whitebit", part)
		}
		if side != string(domain.PositionSideLong) && side != string(domain.PositionSideShort) {
			return nil, fmt.Errorf("-legs: %q: the side is long or short", part)
		}
		if seen[venue] {
			return nil, fmt.Errorf("-legs: %s is named twice", venue)
		}
		seen[venue] = true
		legs = append(legs, legSpec{Venue: venue, Side: domain.PositionSide(side)})
	}
	return legs, nil
}

func parseOptions(args []string, errOut io.Writer) (options, error) {
	var (
		o               options
		legs, maxWallet string
	)
	if len(args) == 0 {
		_, _ = io.WriteString(errOut, usage)
		return o, errors.New("no command")
	}
	o.command = args[0]
	switch o.command {
	case "plan", "run", "gembo", "collect", "close":
	default:
		_, _ = io.WriteString(errOut, usage)
		return o, fmt.Errorf("unknown command %q", o.command)
	}
	fs := flag.NewFlagSet("liquidation-probe "+o.command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&legs, "legs", "", "VENUE:SIDE, comma-separated, e.g. bybit:long,okx:short")
	fs.StringVar(&o.symbol, "symbol", "DOGE/USDT:USDT", "market")
	fs.IntVar(&o.leverage, "leverage", 50, "leverage, 2 to 75; the venue refuses more than it offers (OKX DOGE: 50)")
	fs.DurationVar(&o.maxWait, "max-wait", 6*time.Hour, "close everything if nothing was liquidated by then")
	fs.StringVar(&maxWallet, "max-wallet", "25", "refuse an account with more free USDT than this: use a throwaway sub-account")
	fs.StringVar(&o.outDir, "out", "liquidation-results", "where the results go")
	fs.DurationVar(&o.since, "since", 24*time.Hour, "collect: how far back to read trades (under 7 days)")
	fs.StringVar(&o.config, "config", "configs/config.yaml", "gembo: the config the leverage cap is raised in a copy of")
	fs.StringVar(&o.binDir, "bin-dir", "", "gembo: directory with the five services and gembo")
	fs.StringVar(&o.pgBin, "postgres-bin", "", "gembo: directory with initdb and postgres")
	if err := fs.Parse(args[1:]); err != nil {
		return o, err
	}
	fail := func(format string, a ...any) (options, error) {
		err := fmt.Errorf(format, a...)
		_, _ = fmt.Fprintf(errOut, "liquidation-probe: %v\n", err)
		return o, err
	}
	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	var err error
	if o.legs, err = parseLegs(legs); err != nil {
		return fail("%v", err)
	}
	if o.command == "gembo" && len(o.legs) != 2 {
		return fail("gembo opens a pair: name two legs, one long and one short")
	}
	if o.command == "gembo" && o.legs[0].Side == o.legs[1].Side {
		return fail("gembo opens a pair: one leg long and one short")
	}
	if o.leverage < 2 || o.leverage > maxLeverageFlag {
		return fail("-leverage must be 2 to %d", maxLeverageFlag)
	}
	if o.maxWallet, err = decimal.NewFromString(maxWallet); err != nil || !o.maxWallet.IsPositive() {
		return fail("-max-wallet must be a positive number")
	}
	if o.since <= 0 || o.since >= 7*24*time.Hour {
		return fail("-since must be under 7 days")
	}
	if o.outDir, err = filepath.Abs(o.outDir); err != nil {
		return fail("-out: %v", err)
	}
	return o, nil
}

// liqGetenv makes ciaccounts read LIQ_<VENUE>_... where it says CI_<VENUE>_...,
// so that the CI accounts' keys are never picked up by accident.
func liqGetenv(getenv func(string) string) func(string) string {
	return func(name string) string { return getenv("LIQ_" + strings.TrimPrefix(name, "CI_")) }
}

func credentials(o options, getenv func(string) string) (map[string]domain.ExchangeCredential, error) {
	creds := map[string]domain.ExchangeCredential{}
	for _, leg := range o.legs {
		cred, complete := ciaccounts.Credential(leg.Venue, liqGetenv(getenv))
		if !complete {
			return nil, fmt.Errorf("the %s key is not complete: set LIQ_%s_API_KEY and _API_SECRET (and _API_PASSPHRASE for OKX)",
				leg.Venue, strings.ToUpper(leg.Venue))
		}
		creds[leg.Venue] = cred
	}
	return creds, nil
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
}

func realMain(args []string, getenv func(string) string, in io.Reader, out, errOut io.Writer) int {
	o, err := parseOptions(args, errOut)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	}
	// CCXT and the adapters log through these, and an error of theirs can carry
	// account data.
	slog.SetDefault(slog.New(slog.DiscardHandler))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	a := &app{o: o, in: bufio.NewReader(in), out: out, timing: defaultTiming()}
	if err := a.dispatch(ctx, getenv); err != nil {
		_, _ = fmt.Fprintf(errOut, "liquidation-probe: %v\n", err)
		return 1
	}
	return 0
}
