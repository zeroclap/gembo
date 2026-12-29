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

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

type account struct {
	id        string
	positions []base.ExchangePosition
	readErr   error
	keeps     bool
	closed    []string
}

func (a *account) ID() string { return a.id }
func (a *account) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	return slices.Clone(a.positions), a.readErr
}
func (a *account) CloseMarketOrder(_ context.Context, symbol string, side domain.OrderSide, _ float64, _ string) (*domain.ExchangeOrder, error) {
	a.closed = append(a.closed, string(side)+" "+symbol)
	if !a.keeps {
		a.positions = nil
	}
	return &domain.ExchangeOrder{}, nil
}

func keys(ids ...string) func(string) string {
	set := map[string]string{}
	for _, id := range ids {
		up := strings.ToUpper(id)
		set["CI_"+up+"_API_KEY"], set["CI_"+up+"_API_SECRET"], set["CI_"+up+"_API_PASSPHRASE"] = "k", "s", "p"
	}
	return func(k string) string { return set[k] }
}

func runWith(t *testing.T, accounts map[string]*account, getenv func(string) string, ids ...string) (string, bool) {
	t.Helper()
	open := func(c domain.ExchangeCredential) (accountflat.Venue, error) {
		a, ok := accounts[c.ExchangeID]
		if !ok {
			return nil, errors.New("no account")
		}
		return a, nil
	}
	var out bytes.Buffer
	ok := run(context.Background(), options{exchanges: ids, timeout: 300 * time.Millisecond}, getenv, open, &out)
	return out.String(), ok
}

func TestFlattensEveryAccountAndPrintsOnlyCounts(t *testing.T) {
	btc := base.ExchangePosition{Symbol: "BTC/USDT:USDT", Side: domain.PositionSideLong, Contracts: decimal.RequireFromString("0.5")}
	accounts := map[string]*account{
		"bybit": {id: "bybit", positions: []base.ExchangePosition{btc}},
		"okx":   {id: "okx"},
	}
	out, ok := runWith(t, accounts, keys("bybit", "okx"), "bybit", "okx")
	if !ok {
		t.Fatalf("not ok:\n%s", out)
	}
	want := "bybit found 1\nbybit flat ok\nokx found 0\nokx flat ok\n"
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	if strings.Contains(out, "BTC") || strings.Contains(out, "0.5") {
		t.Errorf("the output names a symbol or an amount:\n%s", out)
	}
	if !slices.Equal(accounts["bybit"].closed, []string{"sell BTC/USDT:USDT"}) {
		t.Errorf("sent %v", accounts["bybit"].closed)
	}
}

func TestFailsWhenAnAccountIsNotFlat(t *testing.T) {
	pos := base.ExchangePosition{Symbol: "BTC/USDT:USDT", Side: domain.PositionSideShort, Contracts: decimal.RequireFromString("1")}
	accounts := map[string]*account{"bybit": {id: "bybit", positions: []base.ExchangePosition{pos}, keeps: true}}
	out, ok := runWith(t, accounts, keys("bybit"), "bybit")
	if ok || !strings.Contains(out, "bybit flat fail") {
		t.Errorf("ok=%v:\n%s", ok, out)
	}
}

func TestFailsWithoutKeysAndSendsNothing(t *testing.T) {
	accounts := map[string]*account{"binance": {id: "binance"}}
	out, ok := runWith(t, accounts, keys(), "binance")
	if ok || out != "binance credentials fail\n" {
		t.Errorf("ok=%v:\n%s", ok, out)
	}
}

func TestAReadThatFailsIsNotFlat(t *testing.T) {
	accounts := map[string]*account{"okx": {id: "okx", readErr: errors.New("401 for key abc123")}}
	out, ok := runWith(t, accounts, keys("okx"), "okx")
	if ok || strings.Contains(out, "abc123") || !strings.Contains(out, "okx flat fail") {
		t.Errorf("ok=%v:\n%s", ok, out)
	}
}

func TestParseFlags(t *testing.T) {
	o, err := parseFlags([]string{"-exchanges", "okx, bybit", "-timeout", "5s"}, io.Discard)
	if err != nil || !slices.Equal(o.exchanges, []string{"okx", "bybit"}) || o.timeout != 5*time.Second {
		t.Errorf("got %+v, %v", o, err)
	}
	for _, args := range [][]string{{"-exchanges", "gate"}, {"extra"}, {"-nope"}} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

// The private CI job starts every private image with -expect-ip and -exchanges, so
// this one must take them, and use no key from another address.
func TestParseFlagsTakesTheJobsArguments(t *testing.T) {
	o, err := parseFlags([]string{"-expect-ip=203.0.113.7", "-exchanges=bybit,okx"}, io.Discard)
	if err != nil || !o.expectIP.Equal(net.ParseIP("203.0.113.7")) || !slices.Equal(o.exchanges, []string{"bybit", "okx"}) {
		t.Errorf("got %+v, %v", o, err)
	}
	if o, err := parseFlags(nil, io.Discard); err != nil || o.expectIP != nil {
		t.Errorf("the check is on by default: %+v, %v", o, err)
	}
	for _, args := range [][]string{{"-expect-ip="}, {"-expect-ip", "gembo.example"}} {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

func TestNoKeyIsUsedFromAnotherAddress(t *testing.T) {
	const expected = "203.0.113.7"
	pos := base.ExchangePosition{Symbol: "BTC/USDT:USDT", Side: domain.PositionSideLong, Contracts: decimal.RequireFromString("1")}

	for _, tc := range []struct {
		name, body string
		ok         bool
		want       string
	}{
		{"expected address", expected, true, "egress_ip ok\nbybit found 1\nbybit flat ok\n"},
		{"another address", "203.0.113.8", false, "egress_ip fail\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			a := &account{id: "bybit", positions: []base.ExchangePosition{pos}}
			opened := false
			open := func(domain.ExchangeCredential) (accountflat.Venue, error) { opened = true; return a, nil }
			o := options{
				exchanges: []string{"bybit"}, timeout: 300 * time.Millisecond,
				expectIP: net.ParseIP(expected), ipURL: srv.URL, ipWait: 200 * time.Millisecond,
				ipAttempt: time.Second, ipPause: 5 * time.Millisecond,
			}
			var out bytes.Buffer
			ok := run(context.Background(), o, keys("bybit"), open, &out)

			if out.String() != tc.want || ok != tc.ok || opened != tc.ok {
				t.Errorf("ok=%v, key used=%v, output %q; want ok=%v, key used=%v, %q", ok, opened, out.String(), tc.ok, tc.ok, tc.want)
			}
			if !tc.ok && len(a.closed) != 0 {
				t.Errorf("an order was sent from another address: %v", a.closed)
			}
		})
	}
}

func TestAVenueTheJobDoesNotHaveStopsTheRun(t *testing.T) {
	open := func(domain.ExchangeCredential) (accountflat.Venue, error) {
		t.Error("an account was opened")
		return nil, errors.New("no")
	}
	getenv := func(name string) string { return map[string]string{ciaccounts.OnlyEnv: "aster"}[name] }
	if code := realMain([]string{"-exchanges=bybit,okx"}, getenv, open); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
}
