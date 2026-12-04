package base_test

import (
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

func ptrFloat(f float64) *float64 { return &f }
func ptrString(s string) *string  { return &s }

func TestMapPosition(t *testing.T) {
	p := ccxt.Position{
		Symbol:           ptrString("BTC/USDT:USDT"),
		Side:             ptrString("long"),
		Contracts:        ptrFloat(5.0),
		EntryPrice:       ptrFloat(42000.0),
		MarkPrice:        ptrFloat(42500.0),
		LiquidationPrice: ptrFloat(35000.0),
		UnrealizedPnl:    ptrFloat(2500.0),
		Leverage:         ptrFloat(10.0),
		MarginMode:       ptrString("cross"),
		Notional:         ptrFloat(212500.0),
	}

	ep := base.MapPosition(p)

	if ep.Symbol != "BTC/USDT:USDT" {
		t.Errorf("Symbol = %q, want %q", ep.Symbol, "BTC/USDT:USDT")
	}
	if ep.Side != "long" {
		t.Errorf("Side = %q, want %q", ep.Side, "long")
	}
	if !ep.Contracts.Equal(decimal.NewFromFloat(5.0)) {
		t.Errorf("Contracts = %s, want 5", ep.Contracts)
	}
	if !ep.EntryPrice.Equal(decimal.NewFromFloat(42000.0)) {
		t.Errorf("EntryPrice = %s, want 42000", ep.EntryPrice)
	}
	if !ep.UnrealizedPnL.Equal(decimal.NewFromFloat(2500.0)) {
		t.Errorf("UnrealizedPnL = %s, want 2500", ep.UnrealizedPnL)
	}
	if ep.MarginMode != "cross" {
		t.Errorf("MarginMode = %q, want %q", ep.MarginMode, "cross")
	}
}

func TestMapBalances(t *testing.T) {
	b := ccxt.Balances{
		Balances: map[string]ccxt.Balance{
			"USDT": {
				Free:  ptrFloat(1000.0),
				Used:  ptrFloat(500.0),
				Total: ptrFloat(1500.0),
			},
		},
	}

	bals := base.MapBalances(b)

	if len(bals) != 1 {
		t.Fatalf("len(bals) = %d, want 1", len(bals))
	}
	bal := bals[0]
	if bal.Currency != "USDT" {
		t.Errorf("Currency = %q, want %q", bal.Currency, "USDT")
	}
	if !bal.Free.Equal(decimal.NewFromFloat(1000.0)) {
		t.Errorf("Free = %s, want 1000", bal.Free)
	}
	if !bal.Used.Equal(decimal.NewFromFloat(500.0)) {
		t.Errorf("Used = %s, want 500", bal.Used)
	}
	if !bal.Total.Equal(decimal.NewFromFloat(1500.0)) {
		t.Errorf("Total = %s, want 1500", bal.Total)
	}
}

func TestMapBalances_Empty(t *testing.T) {
	b := ccxt.Balances{}
	bals := base.MapBalances(b)
	if len(bals) != 0 {
		t.Errorf("len(bals) = %d, want 0 for empty balances", len(bals))
	}
}

func TestMapFundingHistory(t *testing.T) {
	ts := int64(1700000000500)
	rows := []ccxt.FundingHistory{
		{
			Id:        ptrString("tran-1"),
			Symbol:    ptrString("BTC/USDT:USDT"),
			Amount:    ptrFloat(-0.125),
			Code:      ptrString("USDT"),
			Timestamp: &ts,
		},
		{Id: ptrString("no-amount"), Timestamp: &ts},
		{Id: ptrString("no-timestamp"), Amount: ptrFloat(1)},
	}

	got := base.MapFundingHistory(rows)

	if len(got) != 1 {
		t.Fatalf("got %d entries, want only the complete row: %+v", len(got), got)
	}
	e := got[0]
	if e.ID != "tran-1" || e.Symbol != "BTC/USDT:USDT" {
		t.Errorf("ID, Symbol = %q, %q, want tran-1, BTC/USDT:USDT", e.ID, e.Symbol)
	}
	if !e.Amount.Equal(decimal.RequireFromString("-0.125")) {
		t.Errorf("Amount = %s, want -0.125", e.Amount)
	}
	if e.Currency != "USDT" {
		t.Errorf("Currency = %q, want USDT", e.Currency)
	}
	if !e.Timestamp.Equal(time.UnixMilli(ts)) || e.Timestamp.Location() != time.UTC {
		t.Errorf("Timestamp = %s, want %s in UTC", e.Timestamp, time.UnixMilli(ts).UTC())
	}
}

func TestMapFundingHistory_Empty(t *testing.T) {
	if got := base.MapFundingHistory(nil); len(got) != 0 {
		t.Errorf("MapFundingHistory(nil) = %+v, want no entries", got)
	}
}

func TestSinglePosition(t *testing.T) {
	row := func(side string, contracts float64) ccxt.Position {
		return ccxt.Position{Side: &side, Contracts: &contracts}
	}
	for name, tc := range map[string]struct {
		rows      []ccxt.Position
		contracts string // "" means no position
		wantErr   bool
	}{
		"no entry":            {},
		"flat entry":          {rows: []ccxt.Position{row("long", 0)}},
		"entry without size":  {rows: []ccxt.Position{{}}},
		"open":                {rows: []ccxt.Position{row("short", 2)}, contracts: "2"},
		"open after flat":     {rows: []ccxt.Position{row("long", 0), row("short", 3)}, contracts: "3"},
		"long and short open": {rows: []ccxt.Position{row("long", 1), row("short", 1)}, wantErr: true},
	} {
		got, err := base.SinglePosition(tc.rows)
		switch {
		case tc.wantErr:
			if err == nil || got != nil {
				t.Errorf("%s: got %+v, %v; want an error", name, got, err)
			}
		case err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.contracts == "":
			if got != nil {
				t.Errorf("%s: got %+v, want no position", name, got)
			}
		case got == nil || got.Contracts.String() != tc.contracts:
			t.Errorf("%s: got %+v, want %s contracts", name, got, tc.contracts)
		}
	}
}
