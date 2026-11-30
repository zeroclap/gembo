package main

import (
	"bytes"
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
