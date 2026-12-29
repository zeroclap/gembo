package ccxtutil

import (
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// A market as CCXT 4.5.92 states one of Hyperliquid's: USDC quoted and settled,
// the coin's own name in baseName and its upper case in base.
func hyperliquidMarket(coin, base string) ccxt.MarketInterface {
	symbol, usdc := base+"/USDC:USDC", "USDC"
	return ccxt.MarketInterface{Symbol: &symbol, BaseCurrency: &base, BaseName: &coin, QuoteCurrency: &usdc, Settle: &usdc}
}

// Hyperliquid's contracts priced in USDT get the other venues' names, both ways;
// those priced in USDC keep CCXT's.
func TestSharedNames(t *testing.T) {
	for _, tc := range []struct{ coin, ccxtBase, symbol, base, quote string }{
		{"BTC", "BTC", "BTC/USDT:USDT", "BTC", "USDT"},
		{"kPEPE", "KPEPE", "1000PEPE/USDT:USDT", "1000PEPE", "USDT"},
		{"kNEIRO", "KNEIRO", "1000NEIRO/USDT:USDT", "1000NEIRO", "USDT"},
		// An upper-case K is the coin's own letter.
		{"KAS", "KAS", "KAS/USDT:USDT", "KAS", "USDT"},
		{"HYPE", "HYPE", "HYPE/USDC:USDC", "HYPE", "USDC"},
		{"PURR", "PURR", "PURR/USDC:USDC", "PURR", "USDC"},
	} {
		m := hyperliquidMarket(tc.coin, tc.ccxtBase)
		got := MapMarket(m, hyperliquid, time.Time{})
		if got.Symbol != tc.symbol || got.BaseAsset != tc.base || got.QuoteAsset != tc.quote || got.SettleAsset != "USDC" {
			t.Errorf("%s: %s base %s quote %s settle %s, want %s %s %s USDC", tc.coin, got.Symbol, got.BaseAsset, got.QuoteAsset, got.SettleAsset, tc.symbol, tc.base, tc.quote)
		}
		if venue, ok := VenueSymbol(hyperliquid, got.Symbol); !ok || venue != *m.Symbol {
			t.Errorf("%s: venue symbol of %s is %q, %v, want %s", tc.coin, got.Symbol, venue, ok, *m.Symbol)
		}
		if got := PerpetualSymbol(hyperliquid, tc.base); got != tc.symbol {
			t.Errorf("%s: perpetual symbol %s, want %s", tc.coin, got, tc.symbol)
		}
	}

	// Another venue's market is named as CCXT names it, a USDC one too.
	m := hyperliquidMarket("BTC", "BTC")
	if got := SharedSymbol("binance", m); got != "BTC/USDC:USDC" {
		t.Errorf("binance: %s", got)
	}
	if venue, ok := VenueSymbol("binance", "BTC/USDT:USDT"); !ok || venue != "BTC/USDT:USDT" {
		t.Errorf("binance venue symbol %q, %v", venue, ok)
	}

	// Names no contract of Hyperliquid has.
	for _, symbol := range []string{"", "BTC", "BTC/USDC:USDC", "HYPE/USDT:USDT", "BTC/USDT:USDC", "/USDT:USDT", "BTC/USDT"} {
		if venue, ok := VenueSymbol(hyperliquid, symbol); ok {
			t.Errorf("%q: venue symbol %q, want none", symbol, venue)
		}
	}
}
