package okx

import (
	"strconv"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// OKX sends no interval field: CCXT takes the time from fundingTime to
// nextFundingTime of the row. It writes some intervals as "<n>h" and passes the
// others through as milliseconds, so both forms have to reach the domain.
func TestFundingIntervalFromFundingTimes(t *testing.T) {
	api := ccxtpro.NewOkx(nil)
	const fundingTime = int64(1796169600000)

	tests := []struct {
		name   string
		length time.Duration // 0: the row has no nextFundingTime
		want   int
	}{
		{name: "1h", length: time.Hour, want: 1},
		{name: "2h", length: 2 * time.Hour, want: 2},
		{name: "4h", length: 4 * time.Hour, want: 4},
		{name: "6h, passed through by CCXT", length: 6 * time.Hour, want: 6},
		{name: "8h", length: 8 * time.Hour, want: 8},
		{name: "12h, passed through by CCXT", length: 12 * time.Hour, want: 12},
		{name: "16h", length: 16 * time.Hour, want: 16},
		{name: "24h", length: 24 * time.Hour, want: 24},
		{name: "not a whole number of hours", length: 90 * time.Minute},
		{name: "next funding before this one", length: -8 * time.Hour},
		{name: "no next funding time"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := map[string]any{
				"instId":      "BTC-USDT-SWAP",
				"fundingRate": "0.0001",
				"fundingTime": strconv.FormatInt(fundingTime, 10),
			}
			if tt.length != 0 {
				row["nextFundingTime"] = strconv.FormatInt(fundingTime+tt.length.Milliseconds(), 10)
			}
			got := mapFundingRate(api.ParseFundingRate(row), time.Now())
			if got.IntervalHours != tt.want {
				t.Errorf("IntervalHours = %d, want %d", got.IntervalHours, tt.want)
			}
		})
	}
}
