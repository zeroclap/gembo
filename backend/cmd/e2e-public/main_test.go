package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/e2epublic"
)

func TestParseFlagsDefaults(t *testing.T) {
	var stderr bytes.Buffer
	o, err := parseFlags(nil, &stderr)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if o.spec.Exchange != "bybit" || o.mode != e2epublic.ModeLive {
		t.Errorf("exchange/mode = %s/%s, want bybit/live", o.spec.Exchange, o.mode)
	}
	if got := strings.Join(o.spec.Symbols, ","); got != "BTC/USDT:USDT,ETH/USDT:USDT" {
		t.Errorf("symbols = %s, want BTC and ETH perpetuals", got)
	}
	if o.spec.Window != 60*time.Second {
		t.Errorf("live window = %s, want 60s", o.spec.Window)
	}
	if o.fixturesDir != "internal/exchanges/bybit/testdata/fixtures" {
		t.Errorf("fixtures = %s", o.fixturesDir)
	}
}

// A venue that settles in USDC is checked on its USDC perpetuals, and symbols
// named on the command line are taken as they are.
func TestParseFlagsSymbolsFollowTheVenue(t *testing.T) {
	for args, want := range map[string]string{
		"-exchange hyperliquid":                        "BTC/USDC:USDC,ETH/USDC:USDC",
		"-exchange hyperliquid -symbols SOL/USDC:USDC": "SOL/USDC:USDC",
		"-exchange gate":                               "BTC/USDT:USDT,ETH/USDT:USDT",
	} {
		o, err := parseFlags(strings.Fields(args), &bytes.Buffer{})
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		if got := strings.Join(o.spec.Symbols, ","); got != want {
			t.Errorf("%s: symbols %s, want %s", args, got, want)
		}
	}
	if e2epublic.Pairable("hyperliquid") || !e2epublic.Pairable("okx") {
		t.Error("only the USDT venues pair")
	}
}

func TestParseFlagsReplayDefaultsToShortWindow(t *testing.T) {
	o, err := parseFlags([]string{"-mode", "replay"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if o.spec.Window != 10*time.Second {
		t.Errorf("replay window = %s, want 10s", o.spec.Window)
	}
}

func TestParseFlagsOverrides(t *testing.T) {
	o, err := parseFlags([]string{
		"-exchange", "gate", "-mode", "replay", "-window", "3s", "-min-tickers", "9",
		"-max-ticker-age", "2s", "-symbols", "BTC/USDT:USDT, SOL/USDT:USDT ,",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	s := o.spec
	if s.Exchange != "gate" || s.Window != 3*time.Second || s.MinTickers != 9 || s.MaxTickerAge != 2*time.Second {
		t.Errorf("spec = %+v", s)
	}
	if len(s.Symbols) != 2 || s.Symbols[1] != "SOL/USDT:USDT" {
		t.Errorf("symbols = %v, want trimmed list without empties", s.Symbols)
	}
	if o.fixturesDir != "internal/exchanges/gate/testdata/fixtures" {
		t.Errorf("fixtures = %s, want the exchange's directory", o.fixturesDir)
	}
}

func TestParseFlagsRejectsBadInput(t *testing.T) {
	bad := map[string][]string{
		"unknown mode":     {"-mode", "dryrun"},
		"extra argument":   {"bybit"},
		"bad symbol":       {"-symbols", "BTCUSDT"},
		"zero min tickers": {"-min-tickers", "0"},
		"unknown flag":     {"-nope"},
	}
	for name, args := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := parseFlags(args, &bytes.Buffer{}); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestHelpDocumentsTheCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, want 0 for -h", code)
	}
	help := stderr.String()
	for _, want := range []string{"no exchange or account", "replay", "live", "Exit status", "-min-tickers", "-max-ticker-age", "make e2e-public"} {
		if !strings.Contains(help, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestUsageErrorExitsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-mode", "dryrun"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "-mode must be") {
		t.Errorf("stderr = %q, want the reason", stderr.String())
	}
}

// A run that cannot be carried out is a harness error (2), never a pass.
func TestMissingBinariesExitTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := realMain([]string{"-mode", "replay", "-bin-dir", t.TempDir()}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit = %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "make e2e-public-build") {
		t.Errorf("stderr should say how to build the binaries: %s", stderr.String())
	}
}

// ---- -opportunities (issue #238) ---------------------------------------------

func TestOpportunitiesDefaultToEveryRecordedExchangeInReplay(t *testing.T) {
	t.Chdir("../..") // backend/, where the recordings are found by a relative path

	o, err := parseFlags([]string{"-opportunities", "-mode", "replay"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}

	if !o.opportunities {
		t.Fatal("-opportunities must select the run of several exchanges")
	}
	ids := o.oppSpec.Exchanges
	if len(ids) < 2 || !slices.IsSorted(ids) {
		t.Fatalf("exchanges = %v, want every one with a recording, in order", ids)
	}
	for _, id := range ids {
		if want := "internal/exchanges/" + id + "/testdata/fixtures"; o.fixturesDirs[id] != want {
			t.Errorf("recording of %s = %q, want %q", id, o.fixturesDirs[id], want)
		}
		if _, err := os.Stat(filepath.Join(o.fixturesDirs[id], "markets.json")); err != nil {
			t.Errorf("%s has no recording at %s: %v", id, o.fixturesDirs[id], err)
		}
	}
	if o.oppSpec.Window != 10*time.Second || o.oppSpec.PollInterval != 100*time.Millisecond {
		t.Errorf("window/poll = %s/%s, want 10s/100ms: a change of a quote is followed to the poll that reads it", o.oppSpec.Window, o.oppSpec.PollInterval)
	}
	if o.oppSpec.MaxQuoteLag != 500*time.Millisecond || o.oppSpec.MinQuoteChanges <= 0 {
		t.Errorf("quote lag = %s over %d changes, want the 500ms limit of a replay", o.oppSpec.MaxQuoteLag, o.oppSpec.MinQuoteChanges)
	}
	if got := strings.Join(o.oppSpec.Symbols, ","); got != "BTC/USDT:USDT,ETH/USDT:USDT" {
		t.Errorf("symbols = %s", got)
	}
}

func TestOpportunitiesNameTheirExchanges(t *testing.T) {
	o, err := parseFlags([]string{
		"-opportunities", "-exchanges", " okx, bybit ,", "-mode", "replay", "-window", "3s", "-poll", "250ms",
		"-max-ticker-age", "4s", "-symbols", "BTC/USDT:USDT",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}

	s := o.oppSpec
	if got := strings.Join(s.Exchanges, ","); got != "okx,bybit" {
		t.Errorf("exchanges = %s, want them trimmed and in the order given", got)
	}
	if s.Window != 3*time.Second || s.PollInterval != 250*time.Millisecond || s.MaxTickerAge != 4*time.Second || len(s.Symbols) != 1 {
		t.Errorf("spec = %+v", s)
	}
}

func TestOpportunitiesInLiveNeedTheirExchangesNamed(t *testing.T) {
	_, err := parseFlags([]string{"-opportunities"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "-exchanges is required") {
		t.Fatalf("err = %v, want the exchanges to be asked for: live has no recordings to take them from", err)
	}
	o, err := parseFlags([]string{"-opportunities", "-exchanges", "bybit,okx"}, &bytes.Buffer{})
	if err != nil || o.mode != e2epublic.ModeLive || o.oppSpec.Window != 60*time.Second {
		t.Fatalf("err = %v, mode = %s, window = %s; want a live run of 60s", err, o.mode, o.oppSpec.Window)
	}
}

// A flag of a run of one that is given to a run of several would do nothing,
// which is never what whoever gave it meant.
func TestOpportunitiesRefuseTheFlagsOfARunOfOne(t *testing.T) {
	bad := map[string][]string{
		"-exchange":         {"-opportunities", "-exchanges", "bybit,okx", "-exchange", "gate"},
		"-fixtures":         {"-opportunities", "-exchanges", "bybit,okx", "-fixtures", "x"},
		"-min-tickers":      {"-opportunities", "-exchanges", "bybit,okx", "-min-tickers", "3"},
		"-exchanges alone":  {"-exchanges", "bybit,okx"},
		"one exchange only": {"-opportunities", "-exchanges", "bybit"},
		"a repeated one":    {"-opportunities", "-exchanges", "bybit,bybit"},
		"a bad symbol":      {"-opportunities", "-exchanges", "bybit,okx", "-symbols", "BTCUSDT"},
	}
	for name, args := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := parseFlags(args, &bytes.Buffer{}); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestHelpDocumentsTheOpportunitiesRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, want 0 for -h", code)
	}
	for _, want := range []string{"-opportunities", "-exchanges", "arbitrage-worker", "every pair", "book round trip"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

// A run that cannot be carried out is a harness error (2), never a pass: here
// the worker is not built.
func TestOpportunitiesWithoutTheWorkerBuiltExitTwo(t *testing.T) {
	t.Chdir("../..")
	var stdout, stderr bytes.Buffer

	code := realMain([]string{"-opportunities", "-mode", "replay", "-bin-dir", t.TempDir()}, &stdout, &stderr)

	if code != 2 {
		t.Fatalf("exit = %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "make e2e-public-build") {
		t.Errorf("stderr should say how to build the binaries: %s", stderr.String())
	}
}

// How far behind the collector the quotes are is asked of a replay, which is made to change
// the quotes; live quotes change as the venues please.
func TestQuoteLagIsCheckedInReplayOnly(t *testing.T) {
	replay, err := parseFlags([]string{"-opportunities", "-exchanges", "bybit,okx", "-mode", "replay"}, &bytes.Buffer{})
	if err != nil || replay.oppSpec.MaxQuoteLag != 500*time.Millisecond {
		t.Fatalf("replay: err = %v, limit = %s, want 500ms", err, replay.oppSpec.MaxQuoteLag)
	}
	live, err := parseFlags([]string{"-opportunities", "-exchanges", "bybit,okx"}, &bytes.Buffer{})
	if err != nil || live.oppSpec.MaxQuoteLag != 0 {
		t.Fatalf("live: err = %v, limit = %s, want none", err, live.oppSpec.MaxQuoteLag)
	}
	off, err := parseFlags([]string{"-opportunities", "-exchanges", "bybit,okx", "-mode", "replay", "-max-quote-lag", "0"}, &bytes.Buffer{})
	if err != nil || off.oppSpec.MaxQuoteLag != 0 {
		t.Fatalf("replay with 0: err = %v, limit = %s, want none", err, off.oppSpec.MaxQuoteLag)
	}
	wide, err := parseFlags([]string{"-opportunities", "-exchanges", "bybit,okx", "-mode", "replay", "-max-quote-lag", "2s", "-poll", "1s"}, &bytes.Buffer{})
	if err != nil || wide.oppSpec.MaxQuoteLag != 2*time.Second || wide.oppSpec.PollInterval != time.Second {
		t.Fatalf("replay with 2s: err = %v, spec = %+v", err, wide.oppSpec)
	}

	bad := map[string][]string{
		"a live run asked for it":      {"-opportunities", "-exchanges", "bybit,okx", "-max-quote-lag", "1s"},
		"a run of one exchange":        {"-max-quote-lag", "1s"},
		"a poll too slow to tell":      {"-opportunities", "-exchanges", "bybit,okx", "-mode", "replay", "-poll", "1s"},
		"a limit that is not positive": {"-opportunities", "-exchanges", "bybit,okx", "-mode", "replay", "-max-quote-lag", "-1s"},
	}
	for name, args := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := parseFlags(args, &bytes.Buffer{}); err == nil {
				t.Fatal("want error")
			}
		})
	}
}
