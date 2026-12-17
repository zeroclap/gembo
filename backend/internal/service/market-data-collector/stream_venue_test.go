package marketdatacollector

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// streamVenue is an exchange whose ticker stream is a channel the test fills, so
// that a test decides what the collector is handed and how much waits behind it.
type streamVenue struct {
	id      string
	markets []domain.Market
	tickers chan domain.Ticker
}

func (f *streamVenue) ID() string { return f.id }

func (f *streamVenue) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (f *streamVenue) Markets(context.Context) ([]domain.Market, error) { return f.markets, nil }

func (f *streamVenue) Tickers(context.Context, []string) (<-chan domain.Ticker, error) {
	return f.tickers, nil
}

// FundingRates is a stream that never says anything.
func (f *streamVenue) FundingRates(context.Context) (<-chan domain.FundingRate, error) {
	return make(chan domain.FundingRate), nil
}

// tickerSink is a store that takes tickers and nothing else.
type tickerSink struct {
	store.Store
	stored int
}

func (s *tickerSink) SetTicker(context.Context, domain.Ticker) error {
	s.stored++
	return nil
}
