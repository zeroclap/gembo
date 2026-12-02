package arbitrage

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// Each side of an opportunity says when its own quote and funding rate were
// made, so that sides cannot be swapped and a compute time cannot pass for a
// quote time (issue #33).
func TestOpportunitiesCarryTheTimesOfTheirInputs(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	st := newMockStore()
	now := time.Now().UTC()

	times := map[string]domain.QuoteTimes{
		"binance": {SourceTime: now.Add(-5 * time.Second), ReceivedAt: now.Add(-4 * time.Second)},
		"bybit":   {SourceTime: now.Add(-2 * time.Second), ReceivedAt: now.Add(-1 * time.Second)},
	}
	fetched := map[string]time.Time{"binance": now.Add(-40 * time.Second), "bybit": now.Add(-20 * time.Second)}
	// binance has the lower rate (long) and the higher price (sell side).
	rates := map[string]string{"binance": "0.0001", "bybit": "0.0005"}
	prices := map[string][2]string{"binance": {"50100", "50101"}, "bybit": {"49999", "50000"}}

	for ex, qt := range times {
		tk := makeTicker(ex, sym)
		tk.Bid, tk.Ask = d(prices[ex][0]), d(prices[ex][1])
		tk.SourceTime, tk.QuoteReceivedAt = qt.SourceTime, qt.ReceivedAt
		tk.ReceivedAt = now // a later price-only update must not pass for the quote
		fr := makeFundingRate(ex, sym, rates[ex], 8)
		fr.FetchedAt = fetched[ex]
		st.tickers[ex] = []domain.Ticker{tk}
		st.fundingRates[ex] = []domain.FundingRate{fr}
		st.markets[ex] = []domain.Market{makeMarket(ex, sym)}
	}
	venues := []string{"binance", "bybit"}

	if err := NewCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), venues); err != nil {
		t.Fatal(err)
	}
	f := st.arbitrages[sortedKey(sym, "binance", "bybit")].Funding
	if f == nil {
		t.Fatal("no funding opportunity")
	}
	for _, leg := range []domain.ArbitrageLeg{f.Long, f.Short} {
		if leg.Quote != times[leg.ExchangeID] {
			t.Errorf("funding %s quote = %+v, want %+v", leg.ExchangeID, leg.Quote, times[leg.ExchangeID])
		}
		if !leg.FundingFetchedAt.Equal(fetched[leg.ExchangeID]) {
			t.Errorf("funding %s fetched = %s, want %s", leg.ExchangeID, leg.FundingFetchedAt, fetched[leg.ExchangeID])
		}
	}

	if err := NewSpreadCalculator(st, slog.New(slog.DiscardHandler)).Recompute(context.Background(), venues); err != nil {
		t.Fatal(err)
	}
	s := st.arbitrages[sortedKey(sym, "binance", "bybit")].Spread
	if s == nil {
		t.Fatal("no spread opportunity")
	}
	if s.BuyExchangeID != "bybit" || s.SellExchangeID != "binance" {
		t.Fatalf("buy/sell = %s/%s, want bybit/binance", s.BuyExchangeID, s.SellExchangeID)
	}
	if s.BuyQuote != times["bybit"] || s.SellQuote != times["binance"] {
		t.Errorf("spread quotes = buy %+v sell %+v", s.BuyQuote, s.SellQuote)
	}
}
