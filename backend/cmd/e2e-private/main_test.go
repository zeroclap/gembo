package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/e2eprivate"
)

func parse(t *testing.T, args ...string) options {
	t.Helper()
	o, err := parseFlags(args, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags(%v): %v", args, err)
	}
	return o
}

func TestDefaultsRunEverythingAndNameNothing(t *testing.T) {
	o := parse(t)
	if !slices.Equal(o.spec.Suites, e2eprivate.AllSuites) || o.spec.SuitesNamed {
		t.Errorf("suites %v named=%v, want all, not named", o.spec.Suites, o.spec.SuitesNamed)
	}
	if o.spec.Pairs != e2eprivate.PairsAll || o.spec.CloseLeftovers || o.spec.Symbol != "" {
		t.Errorf("got %+v", o.spec)
	}
	if !slices.Equal(o.spec.Venues, []string{"bybit", "binance", "okx"}) {
		t.Errorf("venues %v", o.spec.Venues)
	}
}

func TestSuitesNamedByFlagMustRun(t *testing.T) {
	o := parse(t, "-suites", "funding")
	if !o.spec.SuitesNamed || !slices.Equal(o.spec.Suites, []string{e2eprivate.SuiteFunding}) {
		t.Errorf("got %v named=%v", o.spec.Suites, o.spec.SuitesNamed)
	}
	// "all" typed out is the default and names nothing.
	if parse(t, "-suites", "all").spec.SuitesNamed {
		t.Error("-suites all counts as naming suites")
	}
	o = parse(t, "-suites", "open_close,negative")
	if !o.spec.SuitesNamed || len(o.spec.Suites) != 2 {
		t.Errorf("got %v", o.spec.Suites)
	}
}

func TestFlags(t *testing.T) {
	o := parse(t, "-pairs", "cover", "-symbol", "SOL/USDT:USDT", "-close-leftovers", "-exchanges", "bybit,okx",
		"-deadline", "30m", "-postgres-url", "postgres://x/y")
	if o.spec.Pairs != e2eprivate.PairsCover || o.spec.Symbol != "SOL/USDT:USDT" || !o.spec.CloseLeftovers ||
		!slices.Equal(o.spec.Venues, []string{"bybit", "okx"}) || o.spec.Deadline.Minutes() != 30 || o.postgresURL != "postgres://x/y" {
		t.Errorf("got %+v", o)
	}
}

func TestBadFlagsAreUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"-suites", "nope"}, {"-pairs", "some"}, {"-exchanges", "bybit"}, {"-exchanges", "bybit,gate"},
		{"extra"}, {"-unknown"}, {"-deadline", "-1m"},
	} {
		var out bytes.Buffer
		code := realMain(args, func(string) string { return "" }, &out, io.Discard, func(context.Context, options, func(string) string, io.Writer) (e2eprivate.Report, error) {
			t.Errorf("%v ran", args)
			return e2eprivate.Report{}, nil
		})
		if code != exitUsage {
			t.Errorf("%v: exit %d, want %d", args, code, exitUsage)
		}
	}
	if code := realMain([]string{"-h"}, nil, io.Discard, io.Discard, nil); code != exitPass {
		t.Errorf("-h: exit %d, want %d", code, exitPass)
	}
}

func fakeRunner(rep e2eprivate.Report, err error) runner {
	return func(context.Context, options, func(string) string, io.Writer) (e2eprivate.Report, error) {
		return rep, err
	}
}

func TestExitCodes(t *testing.T) {
	passing := e2eprivate.Report{
		Steps:      []e2eprivate.Step{{Suite: "s", Name: "a", Status: e2eprivate.StatusPass}},
		Cleanup:    []e2eprivate.Leftover{{Venue: "bybit", Flat: true}},
		CleanupRan: true,
	}
	failing := passing
	failing.Cleanup = []e2eprivate.Leftover{{Venue: "bybit", Found: 1}}

	var out, errOut bytes.Buffer
	if code := realMain(nil, nil, &out, &errOut, fakeRunner(passing, nil)); code != exitPass || !strings.Contains(out.String(), "PASS") {
		t.Errorf("passing: %d\n%s", code, out.String())
	}
	out.Reset()
	if code := realMain(nil, nil, &out, &errOut, fakeRunner(failing, nil)); code != exitFail || !strings.Contains(out.String(), "NOT FLAT") {
		t.Errorf("not flat: %d\n%s", code, out.String())
	}
	if code := realMain(nil, nil, &out, &errOut, fakeRunner(e2eprivate.Report{}, errors.New("redis-server not found"))); code != exitFail ||
		!strings.Contains(errOut.String(), "redis-server not found") {
		t.Errorf("error: %d %q", code, errOut.String())
	}
}

func TestMissingKeyStopsBeforeAnythingStartsAndNamesNoKey(t *testing.T) {
	getenv := func(name string) string {
		if name == "CI_BYBIT_API_KEY" || name == "CI_BYBIT_API_SECRET" {
			return "super-secret-value"
		}
		return ""
	}
	o := parse(t, "-bin-dir", t.TempDir())
	_, err := run(context.Background(), o, getenv, io.Discard)
	if err == nil {
		t.Fatal("a run with an incomplete key started")
	}
	if strings.Contains(err.Error(), "super-secret-value") || !strings.Contains(err.Error(), "binance") {
		t.Errorf("error %q: want the venue named and no key", err)
	}
}

func TestDepthReadersCoverTheVenuesOfTheRun(t *testing.T) {
	readers, err := depthReaders([]string{"bybit", "binance", "okx"})
	if err != nil || len(readers) != 3 {
		t.Fatalf("got %v, %v", readers, err)
	}
	if _, err := depthReaders([]string{"gate"}); err == nil {
		t.Error("a venue with no reader was accepted")
	}
}
