package arbitrage

// What an opportunity served before the exit spread was (issue #236) is served
// unchanged: the rates, spreads, fees, net figures, direction and what the API
// recommends. The expected values were taken from the calculators before the
// change, so this file reads only the fields that were there; the exit spread
// is checked in exit_spread_test.go.

import (
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage/recommend"
)

// pinnedQuote is a ticker with the bid and ask given.
func pinnedQuote(exchange, symbol, bid, ask string) domain.Ticker {
	t := makeTicker(exchange, symbol)
	t.Price, t.Bid, t.Ask = d(bid), d(bid), d(ask)
	return t
}

// pinnedPair is a pair of venues with the given funding rates (8 hours, both)
// and quotes, as a calculator reads them.
func pinnedPair(sym, exA, rateA string, tA domain.Ticker, exB, rateB string, tB domain.Ticker) (*exchangeData, *exchangeData) {
	data := func(ex, rate string, t domain.Ticker) *exchangeData {
		return &exchangeData{
			funding: map[string]domain.FundingRate{sym: makeFundingRate(ex, sym, rate, 8)},
			tickers: map[string]domain.Ticker{sym: t},
			markets: map[string]domain.Market{sym: makeMarket(ex, sym)},
		}
	}
	return data(exA, rateA, tA), data(exB, rateB, tB)
}

func is(t *testing.T, name string, got interface{ StringFixed(int32) string }, want string) {
	t.Helper()
	if s := got.StringFixed(10); s != want {
		t.Errorf("%s = %s, want %s", name, s, want)
	}
}

func TestFundingOpportunityIsUnchanged(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	// bybit has the lower rate, so it is long; binance is short.
	dataA, dataB := pinnedPair(sym,
		"binance", "0.0005", pinnedQuote("binance", sym, "100.50", "100.80"),
		"bybit", "0.0001", pinnedQuote("bybit", sym, "100.00", "100.10"))
	calc := NewCalculator(nil, nil)
	arb := calc.computePair(sym, "binance", "bybit", dataA, dataB, time.Now().UTC())
	if arb == nil {
		t.Fatal("no opportunity")
	}
	f := arb.Funding
	if arb.Type != domain.ArbitrageTypeFunding || arb.ExchangeA != "binance" || arb.ExchangeB != "bybit" ||
		f.Long.ExchangeID != "bybit" || f.Short.ExchangeID != "binance" {
		t.Errorf("direction %s/%s on %s/%s, want long bybit, short binance", f.Long.ExchangeID, f.Short.ExchangeID, arb.ExchangeA, arb.ExchangeB)
	}
	is(t, "net rate 8h", f.NetRate8h, "0.0004000000")
	is(t, "apr", f.APR, "43.8000000000")
	is(t, "open spread", f.OpenSpread, "0.3988035892")
	is(t, "open fees", f.Fees.OpenFeesPct, "0.1100000000")
	is(t, "close fees", f.Fees.CloseFeesPct, "0.1100000000")
	is(t, "round trip fees", f.Fees.RoundTripFeesPct, "0.2200000000")
	is(t, "net apr after fees", f.Fees.NetAPRAfterFees, "43.5800000000")
	is(t, "long bid", f.Long.Bid, "100.0000000000")
	is(t, "long ask", f.Long.Ask, "100.1000000000")
	is(t, "short bid", f.Short.Bid, "100.5000000000")
	is(t, "short ask", f.Short.Ask, "100.8000000000")
	if !recommend.Default().IsRecommended(f) {
		t.Error("a pair with a positive net rate and a positive open spread is not recommended")
	}
}

func TestSpreadOpportunityIsUnchanged(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	// Buy on binance (ask 100.00), sell on bybit (bid 100.40).
	dataA, dataB := pinnedPair(sym,
		"binance", "0.0001", pinnedQuote("binance", sym, "99.90", "100.00"),
		"bybit", "0.0001", pinnedQuote("bybit", sym, "100.40", "100.60"))
	calc := NewSpreadCalculator(nil, nil)
	arb := calc.computeSpreadPair(sym, "binance", "bybit", dataA, dataB, time.Now().UTC())
	if arb == nil {
		t.Fatal("no opportunity")
	}
	s := arb.Spread
	if arb.Type != domain.ArbitrageTypeSpread || s.BuyExchangeID != "binance" || s.SellExchangeID != "bybit" {
		t.Errorf("direction buy %s, sell %s, want buy binance, sell bybit", s.BuyExchangeID, s.SellExchangeID)
	}
	is(t, "buy ask", s.BuyAsk, "100.0000000000")
	is(t, "sell bid", s.SellBid, "100.4000000000")
	is(t, "mid price", s.MidPrice, "100.2000000000")
	is(t, "spread abs", s.SpreadAbs, "0.4000000000")
	is(t, "spread pct", s.SpreadPct, "0.3992015968")
	is(t, "open fees", s.Fees.OpenFeesPct, "0.1100000000")
	is(t, "round trip fees", s.Fees.RoundTripFeesPct, "0.2200000000")
	is(t, "net spread", s.NetSpreadPct, "0.1792015968")
}
