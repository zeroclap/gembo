package rulefigures

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var dec = decimal.RequireFromString

type fakeReader struct {
	tickers map[string]domain.Ticker
	rates   map[string]domain.FundingRate
}

func (f fakeReader) GetTicker(_ context.Context, venue, _ string) (*domain.Ticker, error) {
	if k, ok := f.tickers[venue]; ok {
		return &k, nil
	}
	return nil, nil
}

func (f fakeReader) GetFundingRate(_ context.Context, venue, _ string) (*domain.FundingRate, error) {
	if r, ok := f.rates[venue]; ok {
		return &r, nil
	}
	return nil, nil
}

func (f fakeReader) GetMarket(_ context.Context, venue, _ string) (*domain.Market, error) {
	return &domain.Market{ExchangeID: venue, TakerFee: dec("0.0005")}, nil
}

func TestFiguresOfAPair(t *testing.T) {
	now := time.Now()
	quote := func(bid, ask string) domain.Ticker {
		return domain.Ticker{Bid: dec(bid), Ask: dec(ask), SourceTime: now, ReceivedAt: now, QuoteReceivedAt: now}
	}
	r := fakeReader{
		tickers: map[string]domain.Ticker{"a": quote("99", "100"), "b": quote("102", "103")},
		rates: map[string]domain.FundingRate{
			"a": {Rate: dec("0.0001"), IntervalHours: 8, FetchedAt: now},
			"b": {Rate: dec("0.0005"), IntervalHours: 8, FetchedAt: now},
		},
	}
	pair := Read(context.Background(), r, domain.DefaultQualityPolicy(), now, "X", "a", "b")

	in := pair.AtBest(domain.WorkEntry)
	// Buy at 100, sell at 102: 2 over a middle of 101.
	if got := in[domain.FigureSpread].Value.Decimal.StringFixed(4); got != "1.9802" {
		t.Errorf("entry spread %s", got)
	}
	if got := in[domain.FigureFunding8h].Value.Decimal; !got.Equal(dec("0.04")) {
		t.Errorf("funding per 8h %s", got)
	}
	if got := in[domain.FigureFundingAPR].Value.Decimal; !got.Equal(dec("43.8")) {
		t.Errorf("funding APR %s", got)
	}
	// Less 4 taker fees of 0.05 %.
	if got := in[domain.FigureNetAPR].Value.Decimal; !got.Equal(dec("43.6")) {
		t.Errorf("net APR %s", got)
	}
	// Sell at 99, buy back at 103.
	if got := pair.AtBest(domain.WorkExit)[domain.FigureSpread].Value.Decimal; !got.IsPositive() {
		t.Errorf("exit spread %s, want a cost", got)
	}

	delete(r.rates, "b")
	delete(r.tickers, "a")
	without := Read(context.Background(), r, domain.DefaultQualityPolicy(), now, "X", "a", "b").AtBest(domain.WorkEntry)
	for figure, why := range map[domain.Figure]string{
		domain.FigureSpread: "no_quote", domain.FigureFundingAPR: "no_funding_rate",
		domain.FigureFunding8h: "no_funding_rate", domain.FigureNetAPR: "no_funding_rate",
	} {
		if got := without[figure]; got.Value.Valid || got.Unknown != why {
			t.Errorf("%s: %+v, want unknown for %s", figure, got, why)
		}
	}
	if got := Read(context.Background(), nil, domain.DefaultQualityPolicy(), now, "X", "a", "b"); got.Long.QuoteWhy != "no_market_data" {
		t.Errorf("without a store: %+v", got.Long)
	}
}
