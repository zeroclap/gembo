package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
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
