package ccxtutil

import "github.com/shopspring/decimal"

// change24hVenues are the venues whose ticker percentage is verified to be the
// change in percent over a rolling 24 h window (issue #31), not a fraction and
// not the change since the start of a day. CCXT takes it from:
//
//   - aster: the 24 h statistics' openPrice and lastPrice, whose window is 24.00 h (23.95 to
//     24.02 h over 15 contracts) and whose openPrice is the open of Aster's 1-minute candle at
//     openTime, for all 15 compared (issue #243)
//   - binance: the miniTicker's open (o) and close (c)
//   - bitget: change24h, a fraction, times 100, the change of lastPr from
//     open24h. open24h is the price at the minute boundary 24 h ago: it was the
//     close of that 1-minute candle for 48 of 50 contracts; of the two others
//     one was 0.8 bp off it and one had jumped within that minute (2026-12-28,
//     issue #247)
//   - bybit: price24hPcnt, a fraction, times 100
//   - gate: change_percentage, with change_from "24h"
//   - okx: last against open24h (not sodUtc0 or sodUtc8)
//   - whitebit: change of the v4 public ticker, the change in percent of last against the open
//     the v1 ticker states for 24 h ago: that open was the open of the 1-minute candle of 24 h
//     earlier for 9 of 12 contracts and within a tick to 0.1% for the other 3 (2026-12-29,
//     issue #337)
//
// Each venue's integration test, and a test over its recording, compare the
// served value with those raw fields (venuetest.CheckChange24h). HTX is not
// verified (its baseline values did not match the other venues'), so its is not
// served. Nor is KuCoin's: BTC's matched its candle from 24 h
// earlier and ETH, SOL and XRP matched none within ten minutes (issue #242).
// Nor is Hyperliquid's (prevDayPx): it is a price of about 24 h ago, but most
// coins' changed once in 12 minutes, and it was 1.4 to 7 bp off the candle from
// 24 h earlier on the average of eight coins, 20 bp at worst (2026-12-27, issue
// #246).
var change24hVenues = map[string]bool{
	"aster":   true,
	"binance": true,
	"bitget":  true,
	"bybit":   true,
	"gate":    true,
	"okx":     true,

	"whitebit": true,
}

// HasChange24h reports whether this venue's 24 h change is served: it is null
// for every ticker of a venue that is not verified.
func HasChange24h(exchangeID string) bool { return change24hVenues[exchangeID] }

// change24hOf returns a ticker's 24 h change, or null when the venue is not
// verified or reported none. It is never zero by default: zero is a real change.
func change24hOf(exchangeID string, percentage *float64) decimal.NullDecimal {
	if percentage == nil || !change24hVenues[exchangeID] {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(decimal.NewFromFloat(*percentage))
}
