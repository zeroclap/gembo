package gate

import (
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// Gate reports funding_interval in seconds. Rows go through CCXT's own parser,
// which writes some intervals as "<n>h" and passes the others through as
// milliseconds, so both forms have to reach the domain.
func TestFundingIntervalFromContractRow(t *testing.T) {
	api := ccxtpro.NewGate(nil)

	tests := []struct {
		name    string
		seconds any // nil: the row has no funding_interval
		want    int
	}{
		{name: "1h", seconds: float64(3600), want: 1},
		{name: "2h, passed through by CCXT", seconds: float64(7200), want: 2},
		{name: "4h", seconds: float64(14400), want: 4},
		{name: "8h", seconds: float64(28800), want: 8},
		{name: "12h, passed through by CCXT", seconds: float64(43200), want: 12},
		{name: "16h", seconds: float64(57600), want: 16},
		{name: "24h", seconds: float64(86400), want: 24},
		{name: "not a whole number of hours", seconds: float64(5400)},
		{name: "zero", seconds: float64(0)},
		{name: "absent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := map[string]any{"name": "BTC_USDT", "funding_rate": "0.0001"}
			if tt.seconds != nil {
				row["funding_interval"] = tt.seconds
			}
			got := mapFundingRate(api.ParseFundingRate(row), time.Now())
			if got.IntervalHours != tt.want {
				t.Errorf("IntervalHours = %d, want %d", got.IntervalHours, tt.want)
			}
		})
	}
}
