package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// processMode makes the test binary stand in for the command, so that a test
// can see everything a whole run puts on stdout and stderr.
const processMode = "PRIVATE_SMOKE_TEST_PROCESS"

// accountData stands for anything an error or a library could print about an
// account.
const accountData = "uid=12345 balance=100.5"

func TestMain(m *testing.M) {
	switch os.Getenv(processMode) {
	case "main":
		main()
	case "noisy":
		os.Exit(realMain(os.Args[1:], os.Getenv, noisyOpen, nil))
	}
	os.Exit(m.Run())
}

type fakeReader struct {
	balance  func() error
	position func(symbol string) error
	trades   func(q base.TradeQuery) error
	ledger   func(q base.LedgerQuery) error
}

func (f fakeReader) FetchBalance(context.Context) ([]base.Balance, error) {
	if f.balance == nil {
		return nil, nil
	}
	return nil, f.balance()
}

func (f fakeReader) FetchPosition(_ context.Context, symbol string) (*base.ExchangePosition, error) {
	if f.position == nil {
		return nil, nil
	}
	return nil, f.position(symbol)
}

func (f fakeReader) FetchTrades(_ context.Context, q base.TradeQuery) ([]base.Trade, error) {
	if f.trades == nil {
		return nil, nil
	}
	return nil, f.trades(q)
}

func (f fakeReader) FetchLedger(_ context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	if f.ledger == nil {
		return base.LedgerPage{}, nil
	}
	return base.LedgerPage{}, f.ledger(q)
}

// noisyOpen gives an adapter that prints account data every way a library can.
func noisyOpen(domain.ExchangeCredential) (reader, error) {
	shout := func() error {
		fmt.Println(accountData)
		fmt.Fprintln(os.Stderr, accountData)
		log.Println(accountData)
		slog.Error(accountData)
		return errors.New(accountData)
	}
	return fakeReader{
		balance:  shout,
		position: func(string) error { return shout() },
		trades:   func(base.TradeQuery) error { return shout() },
		ledger:   func(base.LedgerQuery) error { return shout() },
	}, nil
}

func allKeys() map[string]string {
	return map[string]string{
		"CI_BYBIT_API_KEY":      "bybit-key",
		"CI_BYBIT_API_SECRET":   "bybit-secret",
		"CI_BINANCE_API_KEY":    "binance-key",
		"CI_BINANCE_API_SECRET": "binance-secret",
		"CI_OKX_API_KEY":        "okx-key",
		"CI_OKX_API_SECRET":     "okx-secret",
		"CI_OKX_API_PASSPHRASE": "okx-passphrase",
	}
}

func lookup(env map[string]string) func(string) string {
	return func(name string) string { return env[name] }
}

func testOptions(venues ...string) options {
	return options{exchanges: venues, symbol: defaultSymbol, timeout: 5 * time.Second}
}

func TestRunPrintsOnlyVerdicts(t *testing.T) {
	var symbols []string
	var queries []base.TradeQuery
	var ledgerQueries []base.LedgerQuery
	open := func(cred domain.ExchangeCredential) (reader, error) {
		f := fakeReader{position: func(symbol string) error {
			symbols = append(symbols, symbol)
			if cred.ExchangeID == "binance" {
				return errors.New(accountData)
			}
			return nil
		}}
		if cred.ExchangeID == "okx" {
			f.balance = func() error { return errors.New(accountData) }
		}
		f.trades = func(q base.TradeQuery) error {
			queries = append(queries, q)
			if cred.ExchangeID == "bybit" {
				return errors.New(accountData)
			}
			return nil
		}
		f.ledger = func(q base.LedgerQuery) error {
			ledgerQueries = append(ledgerQueries, q)
			if cred.ExchangeID == "binance" {
				return errors.New(accountData)
			}
			return nil
		}
		return f, nil
	}

	var out strings.Builder
	passed := run(context.Background(), testOptions("bybit", "binance", "okx"), lookup(allKeys()), open, &out)

	want := "bybit balance ok\nbybit position ok\nbybit trades fail\nbybit ledger ok\n" +
		"binance balance ok\nbinance position fail\nbinance trades ok\nbinance ledger fail\n" +
		"okx balance fail\nokx position ok\nokx trades ok\nokx ledger ok\n"
	if out.String() != want {
		t.Errorf("output:\n%s\nwant:\n%s", out.String(), want)
	}
	if passed {
		t.Error("run passed with failed checks")
	}
	if !slices.Equal(symbols, []string{defaultSymbol, defaultSymbol, defaultSymbol}) {
		t.Errorf("positions read for %v", symbols)
	}
	for _, q := range queries {
		if age := time.Since(q.Since); q.Symbol != defaultSymbol || q.OrderID != "" || age < tradesSince || age > tradesSince+time.Minute {
			t.Errorf("trades read with %+v", q)
		}
	}
	if len(queries) != 3 {
		t.Errorf("trades read %d times, want 3", len(queries))
	}
	// The ledger is read over the same span, with no upper end and no market.
	for _, q := range ledgerQueries {
		if age := time.Since(q.Since); age < tradesSince || age > tradesSince+time.Minute || !q.Until.IsZero() {
			t.Errorf("ledger read with %+v", q)
		}
	}
	if len(ledgerQueries) != 3 {
		t.Errorf("ledger read %d times, want 3", len(ledgerQueries))
	}
}

func TestRunPasses(t *testing.T) {
	open := func(domain.ExchangeCredential) (reader, error) { return fakeReader{}, nil }

	var out strings.Builder
	if !run(context.Background(), testOptions("okx"), lookup(allKeys()), open, &out) {
		t.Errorf("run failed:\n%s", out.String())
	}
	if want := "okx balance ok\nokx position ok\nokx trades ok\nokx ledger ok\n"; out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}
}

// The account's checks print a verdict too, and are left out where the venue is
// not covered.
func TestRunChecksTheAccount(t *testing.T) {
	open := func(domain.ExchangeCredential) (reader, error) { return fakeReader{}, nil }
	o := testOptions("bybit", "whitebit")
	var keys []string
	o.accounts = func(key domain.CredentialKey) (base.AccountReader, error) {
		keys = append(keys, key.APIKey)
		return nil, errors.New(accountData)
	}
	var out strings.Builder
	if run(context.Background(), o, lookup(allKeys()), open, &out) {
		t.Error("run passed")
	}
	for _, line := range []string{"bybit key fail: the venue refused the request\n", "bybit wallets fail: the venue refused the request\n", "bybit networks fail: the venue refused the request\n", "bybit movements_withdrawal fail: the venue refused the request\n"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("no %q in\n%s", line, out.String())
		}
	}
	if strings.Contains(out.String(), "whitebit key") || strings.Contains(out.String(), accountData) || len(keys) == 0 || keys[0] != "bybit-key" {
		t.Errorf("keys %v, output:\n%s", keys, out.String())
	}
	// What the venue does not serve to the key is an answer.
	o.accounts = func(domain.CredentialKey) (base.AccountReader, error) { return unserved{}, nil }
	out.Reset()
	env := map[string]string{"CI_HYPERLIQUID_API_KEY": "address", "CI_HYPERLIQUID_API_SECRET": "wallet"}
	if o.exchanges = []string{"hyperliquid"}; !run(context.Background(), o, lookup(env), open, &out) {
		t.Errorf("output:\n%s", out.String())
	}
}

// unserved is an account whose movements the venue does not list.
type unserved struct{ base.AccountReader }

func (unserved) InspectKey(context.Context) (domain.KeyInfo, error) {
	return domain.KeyInfo{AccountUID: "1"}, nil
}
func (unserved) Wallets(context.Context) []domain.Wallet {
	now := time.Now()
	return []domain.Wallet{{Name: "trading", ReadAt: &now}}
}
func (unserved) Movements(context.Context, base.MovementQuery) ([]domain.Movement, error) {
	return nil, base.Unavailable{Reason: "not listed"}
}

func TestRunGivesEachVenueItsOwnKey(t *testing.T) {
	env := allKeys()
	env["CI_BINANCE_API_SECRET"] = "binance-secret\r\n" // stored from echo

	got := map[string]domain.ExchangeCredential{}
	open := func(cred domain.ExchangeCredential) (reader, error) {
		got[cred.ExchangeID] = cred
		return fakeReader{}, nil
	}
	run(context.Background(), testOptions("bybit", "binance", "okx"), lookup(env), open, io.Discard)

	want := map[string]domain.ExchangeCredential{
		"bybit":   {ID: "bybit", ExchangeID: "bybit", APIKey: "bybit-key", APISecret: "bybit-secret"},
		"binance": {ID: "binance", ExchangeID: "binance", APIKey: "binance-key", APISecret: "binance-secret"},
		"okx":     {ID: "okx", ExchangeID: "okx", APIKey: "okx-key", APISecret: "okx-secret", Passphrase: "okx-passphrase"},
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s got %+v, want %+v", id, got[id], w)
		}
	}
}

func TestRunMissingKeyPartIsNotUsed(t *testing.T) {
	for name := range allKeys() {
		t.Run(name, func(t *testing.T) {
			venue := strings.ToLower(strings.Split(name, "_")[1])
			env := allKeys()
			delete(env, name)
			open := func(domain.ExchangeCredential) (reader, error) {
				t.Error("adapter opened with an incomplete key")
				return fakeReader{}, nil
			}

			var out strings.Builder
			if run(context.Background(), testOptions(venue), lookup(env), open, &out) {
				t.Error("run passed")
			}
			if want := venue + " credentials fail\n"; out.String() != want {
				t.Errorf("output %q, want %q", out.String(), want)
			}
		})
	}
}

func TestRunAdapterThatCannotBeBuiltFails(t *testing.T) {
	open := func(domain.ExchangeCredential) (reader, error) { return nil, errors.New(accountData) }

	var out strings.Builder
	if run(context.Background(), testOptions("bybit"), lookup(allKeys()), open, &out) {
		t.Error("run passed")
	}
	if want := "bybit balance fail\nbybit position fail\nbybit trades fail\nbybit ledger fail\n"; out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}
}

// A read that panics or overruns fails its own check only, and the next one
// gets an adapter of its own.
func TestRunSurvivesPanicAndOverrun(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	for name, balance := range map[string]func() error{
		"panic":   func() error { panic(accountData) },
		"overrun": func() error { <-release; return nil },
	} {
		t.Run(name, func(t *testing.T) {
			var opened atomic.Int32 // an overrun check is still running
			open := func(domain.ExchangeCredential) (reader, error) {
				opened.Add(1)
				return fakeReader{balance: balance}, nil
			}
			o := testOptions("bybit")
			o.timeout = 50 * time.Millisecond

			var out strings.Builder
			if run(context.Background(), o, lookup(allKeys()), open, &out) {
				t.Error("run passed")
			}
			if want := "bybit balance fail\nbybit position ok\nbybit trades ok\nbybit ledger ok\n"; out.String() != want {
				t.Errorf("output %q, want %q", out.String(), want)
			}
			if n := opened.Load(); n != 4 {
				t.Errorf("opened %d adapters, want 4", n)
			}
		})
	}
}

func TestRunEgressIP(t *testing.T) {
	const expected = "203.0.113.7"
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"match", http.StatusOK, expected + "\n", true},
		{"another address", http.StatusOK, "203.0.113.8\n", false},
		{"not an address", http.StatusOK, "<html>busy</html>", false},
		{"empty", http.StatusOK, "", false},
		{"error status", http.StatusTooManyRequests, expected, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			opened := false
			open := func(domain.ExchangeCredential) (reader, error) {
				opened = true
				return fakeReader{}, nil
			}
			o := egressOptions(expected, srv.URL, 200*time.Millisecond)

			var out strings.Builder
			passed := run(context.Background(), o, lookup(allKeys()), open, &out)

			want := "egress_ip fail\n"
			if tc.ok {
				want = "egress_ip ok\nbybit balance ok\nbybit position ok\nbybit trades ok\nbybit ledger ok\n"
			}
			if out.String() != want {
				t.Errorf("output %q, want %q", out.String(), want)
			}
			if passed != tc.ok || opened != tc.ok {
				t.Errorf("passed=%v, key used=%v, want both %v", passed, opened, tc.ok)
			}
		})
	}
}

// egressOptions checks the egress address with pauses short enough for a test.
func egressOptions(ip, url string, wait time.Duration) options {
	o := testOptions("bybit")
	o.expectIP, o.ipURL = net.ParseIP(ip), url
	o.ipWait, o.ipAttempt, o.ipPause = wait, time.Second, 5*time.Millisecond
	return o
}

// A job's network can come up after the job has started, so the check keeps
// asking: a request that hangs, an error and another address are all passed
// over, and the keys are used once the expected address is seen.
func TestRunWaitsForTheEgressIP(t *testing.T) {
	const expected = "203.0.113.7"
	release := make(chan struct{})
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch asked.Add(1) {
		case 1:
			<-release
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			_, _ = io.WriteString(w, "203.0.113.8")
		default:
			_, _ = io.WriteString(w, expected)
		}
	}))
	defer srv.Close()
	defer close(release) // before Close, which waits for the hanging request

	open := func(domain.ExchangeCredential) (reader, error) {
		if n := asked.Load(); n < 4 {
			t.Errorf("key used after %d answers, before the expected address", n)
		}
		return fakeReader{}, nil
	}
	o := egressOptions(expected, srv.URL, 30*time.Second)
	o.ipAttempt = 100 * time.Millisecond

	var out strings.Builder
	if !run(context.Background(), o, lookup(allKeys()), open, &out) {
		t.Error("run failed")
	}
	if want := "egress_ip ok\nbybit balance ok\nbybit position ok\nbybit trades ok\nbybit ledger ok\n"; out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}
}

func TestParseFlags(t *testing.T) {
	o, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.exchanges, []string{"bybit", "binance", "okx", "aster", "hyperliquid", "whitebit"}) ||
		o.symbol != defaultSymbol || o.timeout != defaultTimeout || o.expectIP != nil {
		t.Errorf("defaults: %+v", o)
	}
	if o.ipWait != defaultIPWait || o.ipAttempt != defaultIPAttempt || o.ipPause != defaultIPPause {
		t.Errorf("egress check defaults: %+v", o)
	}

	o, err = parseFlags([]string{"-exchanges", " okx ,bybit", "-expect-ip", "203.0.113.7", "-ip-wait", "5s"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.exchanges, []string{"okx", "bybit"}) || !o.expectIP.Equal(net.ParseIP("203.0.113.7")) || o.ipWait != 5*time.Second {
		t.Errorf("flags: %+v", o)
	}

	for _, args := range [][]string{
		{"-exchanges", "gate"},
		{"-exchanges", ""},
		{"-exchanges", "bybit,"},
		{"-exchanges", "bybit", "okx"},
		{"-expect-ip="},
		{"-expect-ip", "gembo.example"},
	} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

// process runs this test binary as the command, with only env set.
func process(t *testing.T, mode string, env map[string]string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = []string{processMode + "=" + mode}
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut

	var exit *exec.ExitError
	if err := cmd.Run(); errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

func TestProcessKeepsLibraryOutputToItself(t *testing.T) {
	stdout, stderr, code := process(t, "noisy", allKeys(), "-exchanges", "bybit")

	if want := "bybit balance fail\nbybit position fail\nbybit trades fail\nbybit ledger fail\n"; stdout != want {
		t.Errorf("stdout %q, want %q", stdout, want)
	}
	if stderr != "" {
		t.Errorf("stderr %q, want nothing", stderr)
	}
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
}

func TestProcessWithoutKeys(t *testing.T) {
	stdout, stderr, code := process(t, "main", nil)

	want := "bybit credentials fail\nbinance credentials fail\nokx credentials fail\naster credentials fail\nhyperliquid credentials fail\nwhitebit credentials fail\n"
	if stdout != want || stderr != "" || code != 1 {
		t.Errorf("stdout %q, stderr %q, exit code %d", stdout, stderr, code)
	}
}

func TestProcessRefusesBadFlags(t *testing.T) {
	stdout, stderr, code := process(t, "main", nil, "-exchanges", "gate")

	if stdout != "" || !strings.Contains(stderr, `unknown venue "gate"`) || code != 2 {
		t.Errorf("stdout %q, stderr %q, exit code %d", stdout, stderr, code)
	}
}

func TestAVenueTheJobDoesNotHaveStopsTheRun(t *testing.T) {
	open := func(domain.ExchangeCredential) (reader, error) {
		t.Error("an account was opened")
		return nil, errors.New("no")
	}
	code := realMain([]string{"-exchanges=bybit,okx"}, lookup(map[string]string{ciaccounts.OnlyEnv: "aster"}), open, nil)
	if code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
}
