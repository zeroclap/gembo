package venuetest

import (
	"fmt"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// change24hTolerance absorbs the float conversion between CCXT and decimal.
var change24hTolerance = decimal.New(1, -6)

// asterChange24hTolerance is half a unit of the last place of Aster's
// priceChangePercent, which it states to three decimals: -0.518 for the
// -0.518448... its open and last prices give.
var asterChange24hTolerance = decimal.New(5, -4)

// bitgetChange24hTolerance is half a unit of the last place of Bitget's
// change24h in percent: it states a fraction to five decimals.
var bitgetChange24hTolerance = decimal.New(5, -4)

// CheckChange24h compares a mapped ticker's 24 h change with the venue's own
// rolling-window fields in the raw response (issue #31), so that a wrong unit
// (a fraction for a percentage) or a wrong window (a start-of-day open) fails.
func CheckChange24h(exchangeID string, raw ccxt.Ticker, mapped domain.Ticker) error {
	info, ok := raw.Info.(map[string]any)
	if !ok {
		return fmt.Errorf("change_24h %s: raw ticker has no info", mapped.Symbol)
	}
	var missing error
	num := func(key string) decimal.Decimal {
		d, err := decimal.NewFromString(fmt.Sprint(info[key]))
		if (err != nil || info[key] == nil) && missing == nil {
			missing = fmt.Errorf("change_24h %s: raw info has no number in %q (got %v)", mapped.Symbol, key, info[key])
		}
		return d
	}
	percentOf := func(last, open decimal.Decimal) decimal.Decimal {
		if !open.IsPositive() {
			if missing == nil {
				missing = fmt.Errorf("change_24h %s: raw 24h open is %s", mapped.Symbol, open)
			}
			return decimal.Zero
		}
		return last.Sub(open).Mul(decimal.NewFromInt(100)).DivRound(open, 12)
	}

	var want decimal.Decimal
	tolerance := change24hTolerance
	switch exchangeID {
	case "aster":
		want = percentOf(num("lastPrice"), num("openPrice"))
		tolerance = asterChange24hTolerance
	case "binance":
		want = percentOf(num("c"), num("o"))
	case "bitget":
		// From the open and the last price, so that a change since the start
		// of the day (changeUtc24h) would fail as well as a wrong unit.
		want = percentOf(num("lastPr"), num("open24h"))
		tolerance = bitgetChange24hTolerance
	case "bybit":
		want = num("price24hPcnt").Mul(decimal.NewFromInt(100))
	case "gate":
		if info["change_from"] != "24h" {
			return fmt.Errorf("change_24h %s: change_from is %v, want 24h", mapped.Symbol, info["change_from"])
		}
		want = num("change_percentage")
	case "okx":
		want = percentOf(num("last"), num("open24h"))
	case "whitebit":
		// The statistics state no open, so this checks the unit alone; the
		// venue's integration test checks the window against its v1 ticker.
		want = num("change")
	default:
		return fmt.Errorf("change_24h %s: %s has no verified source", mapped.Symbol, exchangeID)
	}
	if missing != nil {
		return missing
	}
	if !mapped.Change24h.Valid {
		return fmt.Errorf("change_24h %s: not served, the venue's fields give %s", mapped.Symbol, want)
	}
	if mapped.Change24h.Decimal.Sub(want).Abs().GreaterThan(tolerance) {
		return fmt.Errorf("change_24h %s: served %s, the venue's fields give %s", mapped.Symbol, mapped.Change24h.Decimal, want)
	}
	return nil
}
