package ccxtutil

import (
	"strings"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// Contracts are paired by symbol, so a venue's contract of the same instrument
// has to be named as the other venues' are (issue #339). Only Hyperliquid's
// differ.
//
// Its perpetuals are margined and settled in USDC, and CCXT names them
// BASE/USDC:USDC, but its contract specification says they are priced in USDT,
// with no USDC/USDT rate applied to the P&L, except HYPE and PURR, which are
// priced in USDC. No reply states which, so the exceptions are listed here. A
// contract priced in USDT is Gembo's BASE/USDT:USDT: the symbol says what is
// priced, and the market's settle asset says what is paid.
//
// A coin that Hyperliquid names with a lower-case k (kPEPE) is a unit of 1,000
// tokens, which Gembo names 1000PEPE, as Binance, Bybit and Aster do.

const hyperliquid = "hyperliquid"

// hyperliquidUSDCPriced are the contracts priced in USDC, by CCXT's base.
var hyperliquidUSDCPriced = map[string]bool{"HYPE": true, "PURR": true}

// SharedSymbol is the symbol Gembo gives m.
func SharedSymbol(exchangeID string, m ccxt.MarketInterface) string {
	symbol, _, _ := sharedNames(exchangeID, m)
	return symbol
}

// sharedNames is the symbol, base and quote Gembo gives m: CCXT's, except on
// Hyperliquid.
func sharedNames(exchangeID string, m ccxt.MarketInterface) (symbol, base, quote string) {
	symbol, base, quote = DerefString(m.Symbol), DerefString(m.BaseCurrency), DerefString(m.QuoteCurrency)
	if exchangeID != hyperliquid || quote != "USDC" || DerefString(m.Settle) != "USDC" || hyperliquidUSDCPriced[base] {
		return symbol, base, quote
	}
	if coin := DerefString(m.BaseName); len(coin) > 1 && coin[0] == 'k' && coin[1] >= 'A' && coin[1] <= 'Z' {
		base = "1000" + coin[1:]
	}
	return base + "/USDT:USDT", base, "USDT"
}

// VenueSymbol is CCXT's symbol of the contract that Gembo calls symbol on a
// venue, which is the same except on Hyperliquid. ok is false when the venue can
// have no contract of that name. No market list is read: a name the venue could
// have but does not gets the symbol it would have.
func VenueSymbol(exchangeID, symbol string) (venue string, ok bool) {
	if exchangeID != hyperliquid {
		return symbol, true
	}
	pair, settle, _ := strings.Cut(symbol, ":")
	base, quote, _ := strings.Cut(pair, "/")
	switch {
	case base == "" || quote != settle:
	case quote == "USDC" && hyperliquidUSDCPriced[base]:
		return symbol, true
	case quote == "USDT" && !hyperliquidUSDCPriced[base]:
		if coin, thousands := strings.CutPrefix(base, "1000"); thousands {
			base = "K" + coin
		}
		return base + "/USDC:USDC", true
	}
	return "", false
}
