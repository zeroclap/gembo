package bybit

import (
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// Rows go through CCXT's own parser, as FetchFundingRates parses them. The
// client has no markets loaded, so CCXT derives no interval of its own, which
// is also what it does for a symbol listed after the markets were loaded.
func TestFundingIntervalComesFromTheRow(t *testing.T) {
	api := ccxtpro.NewBybit(nil)

	tests := []struct {
		name string
		row  map[string]any
		want int
	}{
		{name: "1h", row: map[string]any{"fundingIntervalHour": "1"}, want: 1},
		{name: "2h", row: map[string]any{"fundingIntervalHour": "2"}, want: 2},
		{name: "4h", row: map[string]any{"fundingIntervalHour": "4"}, want: 4},
		{name: "8h", row: map[string]any{"fundingIntervalHour": "8"}, want: 8},
		{name: "dated future reports an empty value", row: map[string]any{"fundingIntervalHour": ""}},
		{name: "field absent", row: map[string]any{}},
		{name: "not a number", row: map[string]any{"fundingIntervalHour": "hourly"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.row["symbol"] = "NEWUSDT"
			tt.row["fundingRate"] = "0.0001"
			got := mapFundingRate(api.ParseFundingRate(tt.row), time.Now())
			if got.IntervalHours != tt.want {
				t.Errorf("IntervalHours = %d, want %d", got.IntervalHours, tt.want)
			}
		})
	}
}

// CCXT's Interval comes from a market cache that is never refreshed, so it must
// neither override the row's interval nor stand in for a missing one.
func TestCachedMarketIntervalIsIgnored(t *testing.T) {
	now := time.Now()
	cached := "8h"

	changed := baseValidFundingRate(now)
	changed.Interval = &cached
	changed.Info = map[string]any{"fundingIntervalHour": "1"}
	if got := mapFundingRate(changed, now).IntervalHours; got != 1 {
		t.Errorf("IntervalHours after Bybit shortened the interval = %d, want 1", got)
	}

	unreported := baseValidFundingRate(now)
	unreported.Interval = &cached
	unreported.Info = map[string]any{"fundingIntervalHour": ""}
	if got := mapFundingRate(unreported, now).IntervalHours; got != 0 {
		t.Errorf("IntervalHours for a row without one = %d, want 0 (unknown)", got)
	}
}
