package positionmanager

import (
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// Whether a fee has to be priced goes by the coin its leg settles in, which on
// Hyperliquid is not the one the symbol names (issue #339).
func TestNeedsFeePriceOfTheLegsCoin(t *testing.T) {
	for _, tc := range []struct {
		venue, currency string
		want            bool
	}{
		{"hyperliquid", "USDC", false},
		{"hyperliquid", "USDT", true},
		{"bybit", "USDT", false},
		{"bybit", "USDC", true},
	} {
		f := domain.Fill{ExchangeID: tc.venue, FeeCurrency: tc.currency, FeeCost: dec("1")}
		if got := needsFeePrice("BTC/USDT:USDT", f); got != tc.want {
			t.Errorf("a %s fee on %s needs a price: %v, want %v", tc.currency, tc.venue, got, tc.want)
		}
	}
}
