package venuetest

import (
	"strings"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestCheckChange24h(t *testing.T) {
	served := func(v string) decimal.NullDecimal {
		return decimal.NewNullDecimal(decimal.RequireFromString(v))
	}
	okxInfo := map[string]any{"last": "102", "open24h": "100", "sodUtc0": "80"}
	tests := []struct {
		name     string
		exchange string
		info     map[string]any
		change   decimal.NullDecimal
		wantErr  string // "" means the check passes
	}{
		// The venue states the percent to three decimals: 45017.4 against 45457.6 is -0.96842.
		{name: "aster states three decimals", exchange: "aster", info: map[string]any{"lastPrice": "45017.4", "openPrice": "45457.6"}, change: served("-0.968")},
		{name: "aster a unit off the last decimal", exchange: "aster", info: map[string]any{"lastPrice": "45017.4", "openPrice": "45457.6"}, change: served("-0.970"), wantErr: "served -0.97,"},
		{name: "aster a fraction for a percentage", exchange: "aster", info: map[string]any{"lastPrice": "45017.4", "openPrice": "45457.6"}, change: served("-0.00968"), wantErr: "served -0.00968"},
		{name: "aster last and open, as the ticker states it", exchange: "aster", info: map[string]any{"lastPrice": "99", "openPrice": "100"}, change: served("-1")},
		{name: "aster no open", exchange: "aster", info: map[string]any{"lastPrice": "99"}, change: served("-1"), wantErr: `no number in "openPrice"`},
		{name: "binance open and close", exchange: "binance", info: map[string]any{"o": "100", "c": "99"}, change: served("-1")},
		// Bitget states the fraction to five decimals: 47950 against 49546.6 is -3.22242 %.
		{name: "bitget rolling open", exchange: "bitget", info: map[string]any{"lastPr": "47950", "open24h": "49546.6", "openUtc": "49256.6"}, change: served("-3.222")},
		{name: "bitget since the day start", exchange: "bitget", info: map[string]any{"lastPr": "47950", "open24h": "49546.6", "openUtc": "49256.6"}, change: served("-2.656"), wantErr: "served -2.656"},
		{name: "bybit fraction as percent", exchange: "bybit", info: map[string]any{"price24hPcnt": "0.012489"}, change: served("1.2489")},
		{name: "bybit fraction left as is", exchange: "bybit", info: map[string]any{"price24hPcnt": "0.012489"}, change: served("0.012489"), wantErr: "served 0.012489"},
		{name: "gate 24h", exchange: "gate", info: map[string]any{"change_percentage": "1.0978", "change_from": "24h"}, change: served("1.0978")},
		{name: "gate since the day start", exchange: "gate", info: map[string]any{"change_percentage": "1.0978", "change_from": "utc0"}, change: served("1.0978"), wantErr: "change_from is utc0"},
		{name: "okx rolling open", exchange: "okx", info: okxInfo, change: served("2")},
		{name: "okx start-of-day open", exchange: "okx", info: okxInfo, change: served("27.5"), wantErr: "served 27.5"},
		{name: "whitebit states the percent", exchange: "whitebit", info: map[string]any{"change": "-0.71"}, change: served("-0.71")},
		{name: "whitebit a fraction for a percentage", exchange: "whitebit", info: map[string]any{"change": "-0.71"}, change: served("-0.0071"), wantErr: "served -0.0071"},
		{name: "whitebit no change", exchange: "whitebit", info: map[string]any{"last_price": "48240.3"}, change: served("-0.71"), wantErr: `no number in "change"`},
		{name: "nothing served", exchange: "okx", info: okxInfo, wantErr: "not served"},
		{name: "field gone", exchange: "okx", info: map[string]any{"last": "102"}, change: served("2"), wantErr: `no number in "open24h"`},
		{name: "unverified venue", exchange: "htx", info: map[string]any{}, change: served("1"), wantErr: "no verified source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckChange24h(tt.exchange, ccxt.Ticker{Info: tt.info},
				domain.Ticker{Symbol: "BTC/USDT:USDT", Change24h: tt.change})
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}
