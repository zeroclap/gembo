package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/outagecheck"
)

// fakeVenue is the calls of a private adapter that a position feed makes, with a
// stream session that an outage replaces, or does not.
type fakeVenue struct {
	base.PrivateExchange

	// replaces is that an outage ends the stream's session and a socket opens when
	// it is over.
	replaces bool
	// floorStops is that REST reads fail from the first outage on.
	floorStops bool
	// churns is that the stream goes on replacing sessions every few
	// milliseconds once an outage has been cut.
	churns bool
	stream chan []base.ExchangePosition

	mu         sync.Mutex
	snap       wsfeed.Snapshot
	refusing   time.Time
	cutOnce    bool
	startError error
}

func newVenue() *fakeVenue {
	return &fakeVenue{replaces: true, stream: make(chan []base.ExchangePosition, 64)}
}

func (f *fakeVenue) Positions(context.Context) (<-chan []base.ExchangePosition, error) {
	if f.startError != nil {
		return nil, f.startError
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = wsfeed.Snapshot{Sessions: 1, Started: time.Now(), Opened: time.Now()}
	return f.stream, nil
}

func (f *fakeVenue) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if time.Now().Before(f.refusing) || (f.floorStops && f.cutOnce) {
		return nil, errors.New("connection refused")
	}
	return nil, nil
}

func (f *fakeVenue) PositionStream() wsfeed.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

// cut is what the proxy does to the venue's connections for d.
func (f *fakeVenue) cut(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cutOnce = true
	f.refusing = time.Now().Add(d)
	if !f.replaces {
		return
	}
	f.snap.Sessions++
	f.snap.Opened = time.Time{}
	time.AfterFunc(d+5*time.Millisecond, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.snap.Opened = time.Now()
		if f.churns {
			go f.churn()
		}
	})
}

func (f *fakeVenue) churn() {
	for range 100 {
		time.Sleep(5 * time.Millisecond)
		f.mu.Lock()
		f.snap.Sessions++
		f.snap.Opened = time.Now()
		f.mu.Unlock()
	}
}

func quickConfig(exchanges ...string) config {
	return config{
		exchanges: exchanges,
		warmup:    20 * time.Millisecond,
		baseline:  30 * time.Millisecond,
		outage:    30 * time.Millisecond,
		schedule:  []time.Duration{0, 40 * time.Millisecond},
		settle:    120 * time.Millisecond,
		recovery:  200 * time.Millisecond,
		floor:     5 * time.Millisecond,
	}
}

// testEnv has the venues' keys, builds the fakes in venues, and cuts them all.
func testEnv(venues map[string]*fakeVenue, built *[]string) env {
	keys := map[string]string{}
	for id := range venues {
		prefix := "CI_" + strings.ToUpper(id) + "_API_"
		keys[prefix+"KEY"], keys[prefix+"SECRET"] = "key-of-"+id, "secret-of-"+id
		if id == "okx" {
			keys[prefix+"PASSPHRASE"] = "passphrase-of-okx"
		}
	}
	return env{
		getenv: func(name string) string { return keys[name] },
		open: func(_ *slog.Logger, c domain.ExchangeCredential) (base.PrivateExchange, error) {
			if built != nil {
				*built = append(*built, c.ExchangeID)
			}
			return venues[c.ExchangeID], nil
		},
		outage: func(d time.Duration) int {
			for _, v := range venues {
				v.cut(d)
			}
			return len(venues)
		},
	}
}

func runQuick(t *testing.T, cfg config, e env) ([]string, string) {
	t.Helper()
	var out bytes.Buffer
	failures := run(context.Background(), cfg, e, slog.New(slog.DiscardHandler), &out)
	return failures, out.String()
}

func TestAFeedWhoseStreamIsReplacedAndWhoseFloorReadsPasses(t *testing.T) {
	venues := map[string]*fakeVenue{"bybit": newVenue(), "okx": newVenue()}

	failures, out := runQuick(t, quickConfig("bybit", "okx"), testEnv(venues, nil))

	if len(failures) != 0 {
		t.Fatalf("failures %v\n%s", failures, out)
	}
	for _, want := range []string{
		"bybit: stream sessions 1 before the outages, 3 after; 0 after the settling time",
		"okx: stream sessions 1 before the outages, 3 after",
		"bybit: notice: delivery was not judged",
		"goroutines:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestAStreamThatIsNotEndedByTheOutagesFails(t *testing.T) {
	stuck := newVenue()
	stuck.replaces = false
	venues := map[string]*fakeVenue{"bybit": newVenue(), "okx": stuck}

	failures, _ := runQuick(t, quickConfig("bybit", "okx"), testEnv(venues, nil))

	if len(failures) == 0 || !strings.HasPrefix(failures[0], "okx: the outages did not end the stream's session") {
		t.Errorf("failures %v", failures)
	}
	for _, f := range failures {
		if strings.HasPrefix(f, "bybit") {
			t.Errorf("bybit failed: %s", f)
		}
	}
}

func TestAFloorThatDoesNotReadAgainFails(t *testing.T) {
	v := newVenue()
	v.floorStops = true

	failures, _ := runQuick(t, quickConfig("bybit"), testEnv(map[string]*fakeVenue{"bybit": v}, nil))

	if len(failures) != 1 || !strings.Contains(failures[0], "no REST read of the positions completed after the last outage ended") {
		t.Errorf("failures %v", failures)
	}
}

func TestAStreamThatKeepsReplacingSessionsFails(t *testing.T) {
	v := newVenue()
	v.churns = true

	failures, _ := runQuick(t, quickConfig("bybit"), testEnv(map[string]*fakeVenue{"bybit": v}, nil))

	if len(failures) != 1 || !strings.Contains(failures[0], "sessions after it had had time to recover") {
		t.Errorf("failures %v", failures)
	}
}

func TestABusyStreamIsJudgedOnDeliveringAgain(t *testing.T) {
	for name, deliverAfter := range map[string]bool{"delivers again": true, "goes silent": false} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			e := testEnv(map[string]*fakeVenue{"bybit": v}, nil)
			cut := e.outage
			e.outage = func(d time.Duration) int {
				defer func() {
					if deliverAfter {
						go func() {
							time.Sleep(d + 20*time.Millisecond)
							v.stream <- []base.ExchangePosition{{Symbol: "BTC/USDT:USDT"}}
						}()
					}
				}()
				return cut(d)
			}
			// Busy: messages through the warmup, baseline and outages.
			done := make(chan struct{})
			go func() {
				defer close(done)
				for range 20 {
					select {
					case v.stream <- []base.ExchangePosition{{Symbol: "BTC/USDT:USDT"}}:
					default:
					}
					time.Sleep(3 * time.Millisecond)
				}
			}()
			cfg := quickConfig("bybit")
			cfg.warmup = 0
			cfg.baseline = 60 * time.Millisecond

			failures, out := runQuick(t, cfg, e)
			<-done

			if deliverAfter {
				if len(failures) != 0 || strings.Contains(out, "delivery was not judged") {
					t.Errorf("failures %v\n%s", failures, out)
				}
				return
			}
			if len(failures) != 1 || !strings.Contains(failures[0], "stream messages in the baseline and none after the last outage") {
				t.Errorf("failures %v\n%s", failures, out)
			}
		})
	}
}

func TestNothingCutFailsTheRun(t *testing.T) {
	e := testEnv(map[string]*fakeVenue{"bybit": newVenue()}, nil)
	e.outage = func(time.Duration) int { return 0 }

	failures, _ := runQuick(t, quickConfig("bybit"), e)

	if !strings.Contains(strings.Join(failures, ";"), "no connection went through the proxy") {
		t.Errorf("failures %v", failures)
	}
}

func TestAVenueWithoutItsKeyIsFailedAndNeverBuilt(t *testing.T) {
	var built []string
	e := testEnv(map[string]*fakeVenue{"bybit": newVenue()}, &built)

	failures, _ := runQuick(t, quickConfig("bybit", "okx"), e)

	if len(failures) != 1 || failures[0] != "okx: the CI test account's key is not in the environment" {
		t.Errorf("failures %v", failures)
	}
	if len(built) != 1 || built[0] != "bybit" {
		t.Errorf("built %v", built)
	}
}

func TestNoKeysMeansNothingRuns(t *testing.T) {
	e := testEnv(nil, nil)
	start := time.Now()

	failures, _ := runQuick(t, quickConfig("bybit"), e)

	if len(failures) != 1 || time.Since(start) > 100*time.Millisecond {
		t.Errorf("failures %v after %s", failures, time.Since(start))
	}
}

func TestAFeedThatCannotStartFailsItsVenue(t *testing.T) {
	v := newVenue()
	v.startError = errors.New("markets unavailable: https://fapi.example.com/x?signature=abc")

	failures, out := runQuick(t, quickConfig("bybit"), testEnv(map[string]*fakeVenue{"bybit": v}, nil))

	if len(failures) != 1 || !strings.Contains(failures[0], "the position feed could not be started") {
		t.Errorf("failures %v", failures)
	}
	if strings.Contains(out+strings.Join(failures, ""), "signature") {
		t.Errorf("what the venue said reached the result:\n%s\n%v", out, failures)
	}
}

// What is printed is counts and times. The key, the secret and the passphrase
// never are, nor what the adapter says when it cannot be built.
func TestTheResultNeverHoldsAKeyOrWhatAVenueSaid(t *testing.T) {
	venues := map[string]*fakeVenue{"bybit": newVenue(), "okx": newVenue()}
	e := testEnv(venues, nil)
	e.open = func(_ *slog.Logger, c domain.ExchangeCredential) (base.PrivateExchange, error) {
		if c.ExchangeID == "okx" {
			return nil, errors.New("bad key " + c.APIKey + " " + c.APISecret)
		}
		return venues[c.ExchangeID], nil
	}

	failures, out := runQuick(t, quickConfig("bybit", "okx"), e)

	all := out + strings.Join(failures, "\n")
	for _, secret := range []string{"key-of-", "secret-of-", "passphrase-of-"} {
		if strings.Contains(all, secret) {
			t.Errorf("the result holds %q:\n%s", secret, all)
		}
	}
	if len(failures) != 1 || failures[0] != "okx: the adapter could not be built" {
		t.Errorf("failures %v", failures)
	}
}

func TestTheAddressIsCheckedBeforeAnyKeyIsUsed(t *testing.T) {
	const expected = "203.0.113.7"
	for name, seen := range map[string]string{"the expected address": expected, "another address": "198.51.100.1"} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, seen+"\n")
			}))
			defer srv.Close()
			var built []string
			e := testEnv(map[string]*fakeVenue{"bybit": newVenue()}, &built)
			keys, keyReads := e.getenv, 0
			e.getenv = func(name string) string {
				keyReads++
				return keys(name)
			}
			cfg := quickConfig("bybit")
			cfg.expectIP, cfg.ipURL, cfg.ipWait = net.ParseIP(expected), srv.URL, 200*time.Millisecond

			failures, out := runQuick(t, cfg, e)

			if seen == expected {
				if len(failures) != 0 || !strings.HasPrefix(out, "egress_ip ok\n") || len(built) != 1 {
					t.Errorf("failures %v, built %v\n%s", failures, built, out)
				}
				return
			}
			if len(failures) != 1 || !strings.Contains(failures[0], "no key was used") || out != "egress_ip fail\n" {
				t.Errorf("failures %v\n%s", failures, out)
			}
			if keyReads != 0 || len(built) != 0 {
				t.Errorf("%d key reads and adapters %v with the wrong address", keyReads, built)
			}
		})
	}
}

// The private CI job starts every private image with -expect-ip and -exchanges, so
// both must be taken, and an address that is missing must not switch the check off.
func TestTheFlagsOfThePrivateCIJob(t *testing.T) {
	getenv := func(string) string { return "" }

	cfg, err := parseFlags([]string{"-expect-ip=203.0.113.7", "-exchanges=bybit,okx"}, getenv, io.Discard)
	if err != nil || !cfg.expectIP.Equal(net.ParseIP("203.0.113.7")) || strings.Join(cfg.exchanges, ",") != "bybit,okx" {
		t.Errorf("config %+v, error %v", cfg, err)
	}
	if cfg, err := parseFlags(nil, getenv, io.Discard); err != nil || cfg.expectIP != nil {
		t.Errorf("without -expect-ip: address %v, error %v", cfg.expectIP, err)
	}
	for _, args := range [][]string{{"-expect-ip="}, {"-expect-ip", "gembo.example"}} {
		if _, err := parseFlags(args, getenv, io.Discard); err == nil {
			t.Errorf("%q: accepted", args)
		}
	}
}

func TestParseFlags(t *testing.T) {
	getenv := func(name string) string {
		if name == "GORACE" {
			return "halt_on_error=0 log_path=/tmp/race"
		}
		return ""
	}
	cfg, err := parseFlags([]string{"-exchanges", "okx, bybit", "-settle", "10s", "-recovery", "40s", "-verbose"}, getenv, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.exchanges, ",") != "okx,bybit" || cfg.settle != 10*time.Second || cfg.recovery != 40*time.Second ||
		!cfg.verbose || cfg.raceLog != "/tmp/race" || len(cfg.schedule) != 5 {
		t.Errorf("config %+v", cfg)
	}

	for name, args := range map[string][]string{
		"an unknown venue":           {"-exchanges", "gate"},
		"an argument":                {"bybit"},
		"a settle past the recovery": {"-settle", "90s", "-recovery", "60s"},
	} {
		var errOut bytes.Buffer
		if _, err := parseFlags(args, getenv, &errOut); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseFlags([]string{"-help"}, getenv, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-help gave %v", err)
	}
}

func TestRaceFailures(t *testing.T) {
	var out bytes.Buffer
	if !outagecheck.RaceEnabled {
		if got := raceFailures("", 1, &out); got != nil || !strings.Contains(out.String(), "not checked") {
			t.Errorf("without -race: %v, %q", got, out.String())
		}
		return
	}

	if got := raceFailures("", 1, &out); len(got) != 1 || !strings.Contains(got[0], "no log_path") {
		t.Errorf("no log_path: %v", got)
	}
	path := filepath.Join(t.TempDir(), "race")
	if got := raceFailures(path, 7, &out); got != nil {
		t.Errorf("no log file: %v", got)
	}
	guarded := "==================\nWARNING: DATA RACE\nWrite at 0x00c000 by goroutine 10:\n" +
		"  github.com/ccxt/ccxt/go/v4.(*BaseExchange).CalculateWsBackoffDelay()\n      /x.go:1 +0x0\n\n" +
		"Previous write at 0x00c000 by goroutine 11:\n" +
		"  github.com/ccxt/ccxt/go/v4.(*BaseExchange).CalculateWsBackoffDelay()\n      /x.go:1 +0x0\n==================\n"
	if err := os.WriteFile(path+"."+strconv.Itoa(7), []byte(guarded), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := raceFailures(path, 7, &out); len(got) != 1 || !strings.Contains(got[0], "1 race reports") {
		t.Errorf("a guarded report: %v", got)
	}
}

func TestARunCanBeNarrowedToSomeOfTheJobsVenues(t *testing.T) {
	only := "okx"
	getenv := func(name string) string {
		if name == ciaccounts.OnlyEnv {
			return only
		}
		return ""
	}
	cfg, err := parseFlags([]string{"-exchanges=bybit,okx"}, getenv, io.Discard)
	if err != nil || strings.Join(cfg.exchanges, ",") != "okx" {
		t.Errorf("config %+v, error %v", cfg, err)
	}
	only = "aster"
	if _, err := parseFlags([]string{"-exchanges=bybit,okx"}, getenv, io.Discard); err == nil {
		t.Error("a venue the job does not have was taken")
	}
}
