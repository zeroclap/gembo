package domain

import "testing"

// A contract settled in its venue's own coin is linear though it is quoted in
// another (issue #339); settled in its base it is not.
func TestMarketLinear(t *testing.T) {
	for _, tc := range []struct {
		venue, quote, settle string
		want                 bool
	}{
		{"bybit", "USDT", "USDT", true},
		{"bybit", "USDT", "USDC", false},
		{"bybit", "USD", "BTC", false},
		{"hyperliquid", "USDT", "USDC", true},
		{"hyperliquid", "USDC", "USDC", true},
		{"hyperliquid", "USDT", "BTC", false},
	} {
		m := Market{ExchangeID: tc.venue, QuoteAsset: tc.quote, SettleAsset: tc.settle}
		if got := m.Linear(); got != tc.want {
			t.Errorf("%s %s settled in %s: linear %v, want %v", tc.venue, tc.quote, tc.settle, got, tc.want)
		}
	}
}
