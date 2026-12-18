package ccxtutil

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"
)

func TestMapTickerChange24h(t *testing.T) {
	pct := func(v float64) *float64 { return &v }
	tests := []struct {
		name       string
		exchange   string
		percentage *float64
		want       string // the JSON value of change_24h
	}{
		{name: "aster", exchange: "aster", percentage: pct(-0.968), want: `"-0.968"`},
		{name: "binance", exchange: "binance", percentage: pct(-0.47), want: `"-0.47"`},
		{name: "bybit", exchange: "bybit", percentage: pct(1.2489), want: `"1.2489"`},
		{name: "gate", exchange: "gate", percentage: pct(1.0978), want: `"1.0978"`},
		{name: "okx", exchange: "okx", percentage: pct(1.5), want: `"1.5"`},
		{name: "a real zero is served", exchange: "okx", percentage: pct(0), want: `"0"`},
		{name: "verified venue without a value", exchange: "binance", percentage: nil, want: `null`},
		{name: "unverified htx", exchange: "htx", percentage: pct(0.49), want: `null`},
		{name: "unverified kucoin", exchange: "kucoin", percentage: pct(370.1), want: `null`},
		{name: "unknown venue", exchange: "newex", percentage: pct(2), want: `null`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			symbol := "BTC/USDT:USDT"
			mapped := MapTicker(ccxt.Ticker{Symbol: &symbol, Percentage: tt.percentage}, tt.exchange, time.Now())
			b, err := json.Marshal(mapped)
			if err != nil {
				t.Fatal(err)
			}
			if want := `"change_24h":` + tt.want; !strings.Contains(string(b), want) {
				t.Errorf("ticker JSON = %s, want it to contain %s", b, want)
			}
		})
	}
}

// Rows already in Redis hold a string, so they must still decode.
func TestChange24hDecodesStoredStringAndNull(t *testing.T) {
	var got struct {
		Change decimal.NullDecimal `json:"change_24h"`
	}
	if err := json.Unmarshal([]byte(`{"change_24h":"3.73"}`), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Change.Valid || got.Change.Decimal.String() != "3.73" {
		t.Errorf("stored string decodes to %+v", got.Change)
	}
	if err := json.Unmarshal([]byte(`{"change_24h":null}`), &got); err != nil {
		t.Fatal(err)
	}
	if got.Change.Valid {
		t.Errorf("null decodes to %+v", got.Change)
	}
}
