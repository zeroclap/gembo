package privatelive

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/e2epublic"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

const (
	bookLevels = 50
	// candidates is how many of the cheapest markets are tried for the funding
	// time and the depth, which cost a request each.
	candidates = 15
)

// marketData is the public data a market is picked from.
type marketData struct {
	venue       string
	markets     func(ctx context.Context) ([]domain.Market, error)
	tickers     func(ctx context.Context) ([]domain.Ticker, error)
	nextFunding func(ctx context.Context, symbol string) (time.Time, error)
	book        func(ctx context.Context, symbol string, limit int) (base.OrderBook, error)
}

// pick returns the cheapest market that passes the owner's rules on one venue
// (issue #73), with the size to trade, leaving out the symbols in held. When none
// does, nothing is sent.
func pick(ctx context.Context, rules e2eprivate.Rules, d marketData, held ...string) (Market, error) {
	markets, err := d.markets(ctx)
	if err != nil {
		return Market{}, fmt.Errorf("read markets: %w", err)
	}
	tickers, err := d.tickers(ctx)
	if err != nil {
		return Market{}, fmt.Errorf("read tickers: %w", err)
	}
	byTicker := make(map[string]domain.Ticker, len(tickers))
	for _, t := range tickers {
		byTicker[t.Symbol] = t
	}
	views := map[string]*e2eprivate.VenueView{}
	for _, m := range markets {
		t, ok := byTicker[m.Symbol]
		if !ok {
			continue
		}
		views[m.Symbol] = &e2eprivate.VenueView{
			Market: m,
			Ticker: e2epublic.TickerView{Ticker: t, Usable: t.Bid.IsPositive() && t.Ask.IsPositive()},
		}
	}
	snap := e2eprivate.Snapshot{
		Now:    time.Now().UTC(),
		Venues: map[string]map[string]*e2eprivate.VenueView{d.venue: views},
	}

	found := e2eprivate.SelectOne(rules, snap, d.venue)
	for i, c := range found {
		if i == candidates {
			break
		}
		if slices.Contains(held, c.Symbol) {
			continue
		}
		next, err := d.nextFunding(ctx, c.Symbol)
		if err != nil || next.IsZero() || time.Until(next) < rules.FundingClear {
			continue
		}
		book, err := d.book(ctx, c.Symbol, bookLevels)
		if err != nil {
			continue
		}
		kept, _ := e2eprivate.ApplyDepth(rules, []e2eprivate.Candidate{c},
			func(string, string) (base.OrderBook, bool) { return book, true })
		if len(kept) == 1 {
			return Market{
				Symbol:       c.Symbol,
				Contracts:    c.Contracts[d.venue],
				ContractSize: ordersize.ContractSize(c.A.Market),
			}, nil
		}
	}
	return Market{}, fmt.Errorf(
		"no market passes the rules on %s: %d of %d passed on volume, spread and size, and none of the first %d is clear of a funding settlement with enough depth",
		d.venue, len(found), len(views), candidates)
}
