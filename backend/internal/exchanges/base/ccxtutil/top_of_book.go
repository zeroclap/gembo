package ccxtutil

import (
	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// topOfBookVenues are the venues whose sizes at the best bid and ask have been
// verified (issue #174). Each states them in contracts, which CCXT, or the
// adapter's own stream client, passes on as they are in BidVolume and AskVolume:
//
//   - aster:   B and A of !bookTicker; a contract is one unit of the base asset (it states none: the
//     minimum order of BTC is 0.001, and 24 h volume times price is its quote volume)
//   - binance: B and A of <symbol>@bookTicker; a contract is one unit of the base asset
//   - bitget:  bidSz and askSz of ticker; a contract is one unit of the base asset (the trades of a
//     minute add up to its candle's volume, 2026-12-28, issue #247)
//   - bybit:   bid1Size and ask1Size of tickers; the same
//   - gate:    B and A of book_ticker; a BTC contract is 0.0001 BTC
//   - htx:     the second number of bid and of ask in market.<contract>.bbo; a BTC contract is 0.001 BTC
//     (contract_size). Unlike its volumes, not doubled: half the sizes of its books are odd (2026-12-27,
//     issue #244)
//   - hyperliquid: sz of bbo; a contract is one unit of the base asset (the trades of a minute add up to
//     its candle's volume, 2026-12-27, issue #246)
//   - kucoin:  bestBidSize and bestAskSize of tickerV2; a BTC contract is 0.001 BTC (multiplier)
//   - okx:     bidSz and askSz of tickers; a BTC contract is 0.01 BTC
//   - whitebit: the sizes of the bookTicker stream; a contract is one unit of the base asset (BTC's
//     amount step is 0.001 and its stated volume matches its candles', 2026-12-29, issue #337)
//
// Read as base units, OKX's BTC would be 100 times deeper than it is, HTX's and KuCoin's
// 1,000 times and Gate's 10,000 times. A venue is added only once its unit is checked, and its tickers
// integration test must call venuetest.CheckTopOfBookSizes. Any other venue
// has no sizes.
var topOfBookVenues = map[string]bool{
	"aster":       true,
	"binance":     true,
	"bitget":      true,
	"bybit":       true,
	"gate":        true,
	"htx":         true,
	"hyperliquid": true,
	"kucoin":      true,
	"okx":         true,
	"whitebit":    true,
}

// SetTopOfBook sets t's BidQty and AskQty, in base units, from the sizes at the
// best bid and ask that raw states in contracts. contractSize is the base asset
// one contract of the market holds. A size stays null when the venue sent none,
// contractSize is not positive (the market is not known), or the venue is not
// one whose unit is verified: a size is never assumed to be in base units.
func SetTopOfBook(t *domain.Ticker, raw ccxt.Ticker, contractSize decimal.Decimal) {
	if !topOfBookVenues[t.ExchangeID] || !contractSize.IsPositive() {
		return
	}
	t.BidQty = baseQty(raw.BidVolume, contractSize)
	t.AskQty = baseQty(raw.AskVolume, contractSize)
}

func baseQty(contracts *float64, contractSize decimal.Decimal) decimal.NullDecimal {
	if contracts == nil || *contracts < 0 {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(decimal.NewFromFloat(*contracts).Mul(contractSize))
}
