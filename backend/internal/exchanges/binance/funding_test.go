package binance

import (
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

func sp(s string) *string { return &s }

func TestWithReportedInterval(t *testing.T) {
	intervals := map[string]ccxt.FundingRate{
		"BLZ/USDT:USDT":   {Symbol: sp("BLZ/USDT:USDT"), Interval: sp("4h")},
		"EMPTY/USDT:USDT": {Symbol: sp("EMPTY/USDT:USDT"), Interval: sp("")},
		"NIL/USDT:USDT":   {Symbol: sp("NIL/USDT:USDT")},
	}

	tests := []struct {
		name string
		in   ccxt.FundingRate
		want string // "" means the interval stays nil (unknown)
	}{
		{name: "filled from fundingInfo", in: ccxt.FundingRate{Symbol: sp("BLZ/USDT:USDT")}, want: "4h"},
		{name: "own interval is kept", in: ccxt.FundingRate{Symbol: sp("BLZ/USDT:USDT"), Interval: sp("8h")}, want: "8h"},
		{name: "symbol not listed stays unknown", in: ccxt.FundingRate{Symbol: sp("BTC/USDT:USDT")}},
		{name: "empty reported interval stays unknown", in: ccxt.FundingRate{Symbol: sp("EMPTY/USDT:USDT")}},
		{name: "nil reported interval stays unknown", in: ccxt.FundingRate{Symbol: sp("NIL/USDT:USDT")}},
		{name: "row without a symbol is left alone", in: ccxt.FundingRate{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withReportedInterval(tt.in, intervals)
			switch {
			case tt.want == "" && got.Interval != nil:
				t.Fatalf("interval = %q, want nil (unknown)", *got.Interval)
			case tt.want != "" && (got.Interval == nil || *got.Interval != tt.want):
				t.Fatalf("interval = %v, want %q", got.Interval, tt.want)
			}
		})
	}
}

// fundingInfo reports whole hours in fundingIntervalHours. The rows go through
// CCXT's own parser.
func TestFundingInfoHoursReachTheDomain(t *testing.T) {
	api := ccxtpro.NewBinance(nil)
	for _, hours := range []int{1, 2, 4, 6, 8, 12, 24} {
		info := api.ParseFundingRate(map[string]any{"symbol": "BTCUSDT", "fundingIntervalHours": float64(hours)})
		row := ccxt.FundingRate{Symbol: info.Symbol}
		merged := withReportedInterval(row, map[string]ccxt.FundingRate{*info.Symbol: info})
		if got := mapFundingRate(merged, time.Now()).IntervalHours; got != hours {
			t.Errorf("fundingIntervalHours %d: IntervalHours = %d", hours, got)
		}
	}
}

// The unknown case must reach the domain as IntervalHours 0, which the
// calculators exclude; it must not be defaulted on the way.
func TestUnlistedSymbolMapsToUnknownInterval(t *testing.T) {
	fr := withReportedInterval(ccxt.FundingRate{Symbol: sp("BTC/USDT:USDT")}, map[string]ccxt.FundingRate{})
	if got := mapFundingRate(fr, time.Now()).IntervalHours; got != 0 {
		t.Fatalf("IntervalHours = %d, want 0 (unknown)", got)
	}
}

func TestReportedIntervalMapsToHours(t *testing.T) {
	fr := withReportedInterval(ccxt.FundingRate{Symbol: sp("BLZ/USDT:USDT")},
		map[string]ccxt.FundingRate{"BLZ/USDT:USDT": {Interval: sp("4h")}})
	if got := mapFundingRate(fr, time.Now()).IntervalHours; got != 4 {
		t.Fatalf("IntervalHours = %d, want 4", got)
	}
}
