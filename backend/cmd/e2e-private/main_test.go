package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/egressip"
)

func parse(t *testing.T, args ...string) options {
	t.Helper()
	return parseEnv(t, nil, args...)
}

// parseEnv parses args with env as the environment.
func parseEnv(t *testing.T, env map[string]string, args ...string) options {
	t.Helper()
	o, err := parseFlags(args, func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags(%v, %v): %v", args, env, err)
	}
	return o
}

func TestDefaultsRunEverythingAndNameNothing(t *testing.T) {
	o := parse(t)
	if !slices.Equal(o.spec.Suites, e2eprivate.DefaultSuites()) || o.spec.SuitesNamed {
		t.Errorf("suites %v named=%v, want all, not named", o.spec.Suites, o.spec.SuitesNamed)
	}
	if o.spec.Pairs != e2eprivate.PairsAll || o.spec.CloseLeftovers || o.spec.Symbol != "" {
		t.Errorf("got %+v", o.spec)
	}
	if !slices.Equal(o.spec.Venues, []string{"bybit", "binance", "okx", "aster"}) {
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

// The private CI job is started with the run flags as variables, so that its own
// arguments, which carry -expect-ip, are not replaced.
func TestRunFlagsComeFromTheEnvironment(t *testing.T) {
	o := parseEnv(t, map[string]string{
		envSuites: "open_close,negative", envPairs: "cover", envSymbol: "SOL/USDT:USDT", envCloseLeftovers: "true",
	})
	if !slices.Equal(o.spec.Suites, []string{e2eprivate.SuiteOpenClose, e2eprivate.SuiteNegative}) || !o.spec.SuitesNamed ||
		o.spec.Pairs != e2eprivate.PairsCover || o.spec.Symbol != "SOL/USDT:USDT" || !o.spec.CloseLeftovers {
		t.Errorf("got %+v", o.spec)
	}

	// Naming funding by variable binds the run to it, as the flag does.
	if o := parseEnv(t, map[string]string{envSuites: "funding"}); !o.spec.SuitesNamed || !slices.Equal(o.spec.Suites, []string{e2eprivate.SuiteFunding}) {
		t.Errorf("funding from the variable: %v named=%v", o.spec.Suites, o.spec.SuitesNamed)
	}

	// What the workflow sends for a run with no choices made is the default run.
	o = parseEnv(t, map[string]string{envSuites: "all", envPairs: "all", envCloseLeftovers: "false"})
	if !slices.Equal(o.spec.Suites, e2eprivate.DefaultSuites()) || o.spec.SuitesNamed || o.spec.Pairs != e2eprivate.PairsAll ||
		o.spec.Symbol != "" || o.spec.CloseLeftovers {
		t.Errorf("got %+v", o.spec)
	}

	// Unset and blank variables change nothing.
	o = parseEnv(t, map[string]string{envSuites: "  ", envPairs: "", envSymbol: " ", envCloseLeftovers: ""})
	if !slices.Equal(o.spec.Suites, e2eprivate.DefaultSuites()) || o.spec.SuitesNamed || o.spec.Pairs != e2eprivate.PairsAll ||
		o.spec.Symbol != "" || o.spec.CloseLeftovers {
		t.Errorf("blank variables changed the run: %+v", o.spec)
	}
}

func TestFlagsOverrideTheEnvironment(t *testing.T) {
	o := parseEnv(t, map[string]string{
		envSuites: "negative", envPairs: "cover", envSymbol: "SOL/USDT:USDT", envCloseLeftovers: "true",
	}, "-suites", "funding", "-pairs", "one", "-symbol", "BTC/USDT:USDT", "-close-leftovers=false")
	if !slices.Equal(o.spec.Suites, []string{e2eprivate.SuiteFunding}) || o.spec.Pairs != e2eprivate.PairsOne ||
		o.spec.Symbol != "BTC/USDT:USDT" || o.spec.CloseLeftovers {
		t.Errorf("got %+v", o.spec)
	}
	// A flag that says "all" is the default run, whatever the variable says.
	if o := parseEnv(t, map[string]string{envSuites: "negative"}, "-suites", "all"); o.spec.SuitesNamed || len(o.spec.Suites) != len(e2eprivate.DefaultSuites()) {
		t.Errorf("-suites all did not override: %v named=%v", o.spec.Suites, o.spec.SuitesNamed)
	}
}

// A wrong value must stop the run, never fall back to a default: -close-leftovers
// closes positions, and a wrong suite is not one the owner chose.
func TestBadRunVariablesAreUsageErrors(t *testing.T) {
	for _, env := range []map[string]string{
		{envSuites: "nope"},
		{envPairs: "some"},
		{envCloseLeftovers: "yes please"},
		{envCloseLeftovers: "maybe"},
	} {
		var errOut bytes.Buffer
		if _, err := parseFlags(nil, func(name string) string { return env[name] }, &errOut); err == nil {
			t.Errorf("%v was accepted", env)
		}
		for _, v := range env {
			if !strings.Contains(errOut.String(), v) {
				t.Errorf("%v: the complaint %q does not say what was wrong", env, errOut.String())
			}
		}
	}
}

func TestEgressFlags(t *testing.T) {
	o := parse(t)
	if o.expectIP != nil || o.ipURL != egressip.DefaultURL || o.ipWait != egressip.DefaultWait {
		t.Errorf("defaults: %+v", o)
	}
	// The job's own arguments, as infra/ci-private/main.tf sets them.
	o = parse(t, "-expect-ip=203.0.113.7", "-exchanges=bybit,okx", "-ip-wait", "5s")
	if !o.expectIP.Equal(net.ParseIP("203.0.113.7")) || o.ipWait != 5*time.Second || !slices.Equal(o.spec.Venues, []string{"bybit", "okx"}) {
		t.Errorf("got %+v", o)
	}
	// An empty or malformed address never switches the check off.
	for _, args := range [][]string{{"-expect-ip="}, {"-expect-ip", ""}, {"-expect-ip", "gembo.example"}} {
		if _, err := parseFlags(args, nil, io.Discard); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

// Nothing is read, stored or started before the run has been seen at the address
// the keys are bound to.
func TestEgressIsCheckedBeforeAnyKeyIsUsed(t *testing.T) {
	const expected = "203.0.113.7"
	keysRead := false
	getenv := func(string) string { keysRead = true; return "" }

	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{"match", expected, true},
		{"another address", "203.0.113.8", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keysRead = false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			o := parse(t, "-bin-dir", t.TempDir(), "-expect-ip", expected, "-ip-url", srv.URL, "-ip-wait", "200ms")
			o.ipAttempt, o.ipPause = time.Second, 5*time.Millisecond

			var out bytes.Buffer
			_, err := run(context.Background(), o, getenv, &out)

			// With the address right, the run goes on to the keys, which this
			// environment does not have, and stops there.
			switch {
			case tc.ok && (!keysRead || err == nil || strings.Contains(err.Error(), "egress")):
				t.Errorf("keys read=%v, err=%v: want the run to go on to the keys", keysRead, err)
			case !tc.ok && (keysRead || err == nil || !strings.Contains(err.Error(), "egress")):
				t.Errorf("keys read=%v, err=%v: want a stop at the egress check", keysRead, err)
			}
			want := "egress_ip fail\n"
			if tc.ok {
				want = "egress_ip ok\n"
			}
			if out.String() != want {
				t.Errorf("output %q, want %q", out.String(), want)
			}
		})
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

func TestARunCanBeNarrowedToSomeOfTheJobsVenues(t *testing.T) {
	o := parseEnv(t, map[string]string{ciaccounts.OnlyEnv: "aster,bybit"}, "-exchanges=bybit,okx,aster")
	if !slices.Equal(o.spec.Venues, []string{"bybit", "aster"}) {
		t.Errorf("venues %v", o.spec.Venues)
	}
	// One venue makes no pair, and a venue the job does not have is not added.
	for _, only := range []string{"aster", "bybit,binance"} {
		getenv := func(name string) string { return map[string]string{ciaccounts.OnlyEnv: only}[name] }
		if _, err := parseFlags([]string{"-exchanges=bybit,okx,aster"}, getenv, io.Discard); err == nil {
			t.Errorf("%q: accepted", only)
		}
	}
}
