package ccxtutil

import "github.com/shopspring/decimal"

// change24hVenues are the venues whose ticker percentage is verified to be the
// change in percent over a rolling 24 h window (issue #31), not a fraction and
// not the change since the start of a day. CCXT takes it from:
//
//   - binance: the miniTicker's open (o) and close (c)
//   - bybit: price24hPcnt, a fraction, times 100
//   - gate: change_percentage, with change_from "24h"
//   - okx: last against open24h (not sodUtc0 or sodUtc8)
//
// Each venue's integration test, and a test over its recording, compare the
// served value with those raw fields (venuetest.CheckChange24h). HTX and Aster
// are not verified (their baseline values did not match the other venues'), so
// theirs is not served.
var change24hVenues = map[string]bool{
	"binance": true,
	"bybit":   true,
	"gate":    true,
	"okx":     true,
}

// change24hOf returns a ticker's 24 h change, or null when the venue is not
// verified or reported none. It is never zero by default: zero is a real change.
func change24hOf(exchangeID string, percentage *float64) decimal.NullDecimal {
	if percentage == nil || !change24hVenues[exchangeID] {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(decimal.NewFromFloat(*percentage))
}
