package exchanges

import (
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// ccxtutil.MapMarket reads precision.amount as the order amount increment,
// which holds only in CCXT's TICK_SIZE precision mode: in the other modes the
// same field counts decimal places or significant digits. A venue whose CCXT
// class changes mode, or a new venue in another mode, must fail here.
func TestVenuesReportAmountPrecisionAsStep(t *testing.T) {
	modes := map[string]int{
		"aster":       ccxtpro.NewAster(nil).PrecisionMode,
		"binance":     ccxtpro.NewBinance(nil).PrecisionMode,
		"bitget":      ccxtpro.NewBitget(nil).PrecisionMode,
		"bybit":       ccxtpro.NewBybit(nil).PrecisionMode,
		"gate":        ccxtpro.NewGate(nil).PrecisionMode,
		"htx":         ccxtpro.NewHtx(nil).PrecisionMode,
		"hyperliquid": ccxtpro.NewHyperliquid(nil).PrecisionMode,
		"kucoin":      ccxtpro.NewKucoinfutures(nil).PrecisionMode,
		"okx":         ccxtpro.NewOkx(nil).PrecisionMode,
		"whitebit":    ccxtpro.NewWhitebit(nil).PrecisionMode,
	}
	for venue, mode := range modes {
		if mode != ccxt.TICK_SIZE {
			t.Errorf("%s precision mode = %d, want TICK_SIZE (%d)", venue, mode, ccxt.TICK_SIZE)
		}
	}
}
