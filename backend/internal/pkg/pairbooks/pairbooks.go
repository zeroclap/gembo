// Package pairbooks reads the order books of a pair's two markets and says what
// a size would fill at in them (issues #176 and #177). The API reads them for a
// simulation, an open preflight and the create of a position with a max impact;
// position-manager reads them again right before each order of such a position.
// Both come through here, and through OverLimit, so that the two answer the same
// way. Nothing here sends an order or uses a credential, and nothing is cached.
//
// internal/pkg/depth does the arithmetic.
package pairbooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/depth"
)

const (
	// Levels is how many levels a side are read: Binance's cheapest tier, and
	// enough up to $1,000 on the pairs measured on #162.
	Levels = 50
	// Timeout bounds one book read; a venue's first also loads its markets. It is
	// under the API server's default write timeout, so that the reply says which
	// book was slow.
	Timeout = 8 * time.Second
	// errorLimit bounds how much of a venue's error an issue repeats.
	errorLimit = 200
)

// Markets is where a market's contract size is read from.
type Markets interface {
	GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error)
}

// Source is what the two books are read with.
type Source struct {
	Markets Markets
	// Reader is the book reader of a venue, and false when it has none.
	Reader func(exchangeID string) (base.DepthReader, bool)
	// Quality says which books are too old to use.
	Quality domain.QualityPolicy
	// Allow, when set, is asked before the venues are, after everything that can
	// be told without them. Its error is returned as it is, and nothing is read.
	Allow func(longID, shortID string) error
}

// leg is one leg's book, read and checked.
type leg struct {
	exchangeID   string
	side         domain.PositionSide
	contractSize decimal.Decimal
	book         base.OrderBook
}

func (l leg) issue(reason, message string) domain.DepthIssue {
	return domain.DepthIssue{ExchangeID: l.exchangeID, Side: l.side, Reason: reason, Message: message}
}

// Books are the books of both legs, each read once and usable.
type Books struct{ long, short leg }

// Best are the prices a market order takes first: the long leg's best ask and
// the short leg's best bid.
func (b *Books) Best() (longAsk, shortBid decimal.Decimal) {
	return b.long.book.Asks[0].Price, b.short.book.Bids[0].Price
}

// Read reads both legs' books, in parallel. It returns them only when both can
// be used, and otherwise says why not: nothing is worked out from one book, or
// from a book that is old or is none. The error is Allow's, or the market
// store's.
func (s Source) Read(ctx context.Context, symbol, longID, shortID string) (*Books, []domain.DepthIssue, error) {
	books := &Books{
		long:  leg{exchangeID: longID, side: domain.PositionSideLong},
		short: leg{exchangeID: shortID, side: domain.PositionSideShort},
	}
	legs := []*leg{&books.long, &books.short}

	// What can be told without asking a venue comes first, so that a pair that
	// cannot be walked spends nothing.
	issues := []domain.DepthIssue{}
	readers := make([]base.DepthReader, len(legs))
	for i, l := range legs {
		reader, ok := s.Reader(l.exchangeID)
		if !ok {
			issues = append(issues, l.issue(domain.DepthNoReader, "no order book is read for this exchange"))
			continue
		}
		readers[i] = reader
		m, err := s.Markets.GetMarket(ctx, l.exchangeID, symbol)
		if err != nil {
			return nil, nil, fmt.Errorf("load market %s/%s: %w", l.exchangeID, symbol, err)
		}
		switch {
		case m == nil:
			issues = append(issues, l.issue(domain.DepthNoMarket, "the market is not known"))
		case m.SettleAsset != m.QuoteAsset:
			issues = append(issues, l.issue(domain.DepthNoMarket, "not a linear contract: its sizes are not in the base asset"))
		case !m.ContractSize.IsPositive():
			// Never taken as 1: see internal/pkg/depth.
			issues = append(issues, l.issue(domain.DepthNoMarket, "the market states no contract size"))
		default:
			l.contractSize = m.ContractSize
		}
	}
	if len(issues) > 0 {
		return nil, issues, nil
	}

	if s.Allow != nil {
		if err := s.Allow(longID, shortID); err != nil {
			return nil, nil, err
		}
	}

	failed := make([]*domain.DepthIssue, len(legs))
	var wg sync.WaitGroup
	for i, l := range legs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			requestCtx, cancel := context.WithTimeout(ctx, Timeout)
			defer cancel()
			// CCXT cannot be cancelled: a call that outlives the request is left
			// to end on its own.
			book, err := ccxtutil.WatchWithContext(requestCtx, func() (base.OrderBook, error) {
				return readers[i].FetchOrderBook(requestCtx, symbol, Levels)
			})
			if err != nil {
				slog.Warn("read order book", "exchange", l.exchangeID, "symbol", symbol, "error", err)
				issue := l.issue(domain.DepthReadFailed, "the book could not be read: "+shortError(err))
				failed[i] = &issue
				return
			}
			if err := book.CheckUsable(time.Now(), s.Quality); err != nil {
				issue := l.issue(domain.DepthUnusableBook, "the book cannot be used: "+err.Error())
				failed[i] = &issue
				return
			}
			l.book = book
		}()
	}
	wg.Wait()

	for _, f := range failed {
		if f != nil {
			issues = append(issues, *f)
		}
	}
	if len(issues) > 0 {
		return nil, issues, nil
	}
	return books, issues, nil
}

// shortError is a venue's error on one line and no longer than a reply should
// repeat. CCXT can put a whole page in one.
func shortError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("no answer in %s", Timeout)
	}
	text := []rune(strings.Join(strings.Fields(err.Error()), " "))
	if len(text) > errorLimit {
		return string(text[:errorLimit]) + "..."
	}
	return string(text)
}

// Walk walks qty base units in and out of both books.
func (b *Books) Walk(qty decimal.Decimal) (*domain.PairDepth, error) {
	w, err := depth.WalkPair(b.long.book.Depth(b.long.contractSize), b.short.book.Depth(b.short.contractSize), qty)
	if err != nil {
		return nil, fmt.Errorf("walk the order books: %w", err)
	}
	return &domain.PairDepth{
		Quantity:       qty,
		Long:           b.long.depth(w.LongMid, w.LongIn, w.LongOut),
		Short:          b.short.depth(w.ShortMid, w.ShortIn, w.ShortOut),
		EntrySpreadPct: w.EntrySpreadPct,
		ExitSpreadPct:  w.ExitSpreadPct,
	}, nil
}

func (l leg) depth(mid decimal.Decimal, in, out depth.Result) domain.LegDepth {
	fill := func(r depth.Result) domain.DepthFill {
		return domain.DepthFill{
			AvgPrice:      r.AvgPrice,
			WorstPrice:    r.WorstPrice,
			ImpactPct:     r.ImpactPct,
			BeyondBestPct: r.BeyondBestPct,
			Exhausted:     r.Exhausted,
			ImpactOverPct: r.ImpactOverPct,
		}
	}
	return domain.LegDepth{
		ExchangeID: l.exchangeID,
		Mid:        mid,
		In:         fill(in),
		Out:        fill(out),
		BookTime:   l.book.SourceTime,
		AgeMs:      max(0, l.book.ReceivedAt.Sub(l.book.SourceTime).Milliseconds()),
	}
}

// ImpactText is a fill's impact as a message states it.
func ImpactText(f domain.DepthFill) string {
	switch {
	case !f.Exhausted:
		return f.ImpactPct.Decimal.Round(6).String() + "%"
	case f.ImpactOverPct.Valid:
		return "over " + f.ImpactOverPct.Decimal.Round(6).String() + "%"
	}
	return "unknown, with no levels"
}

// OverLimit is why an open order of the walked size, d.Quantity, is over a max
// impact of limit percent: each leg whose book cannot fill it, or fills it more
// than limit from the middle of its book, going in. It is empty when both legs
// are within the limit. Coming out is not looked at: a close is never held back
// for depth (#162, D1).
func OverLimit(d *domain.PairDepth, limit decimal.Decimal) []domain.DepthIssue {
	var out []domain.DepthIssue
	for _, l := range []struct {
		side domain.PositionSide
		leg  domain.LegDepth
	}{{domain.PositionSideLong, d.Long}, {domain.PositionSideShort, d.Short}} {
		in := l.leg.In
		age := time.Duration(l.leg.AgeMs) * time.Millisecond
		var reason, message string
		switch {
		case in.Exhausted:
			reason = domain.DepthNotEnoughDepth
			message = fmt.Sprintf("the %d levels read hold less than %s: the impact going in is %s, the limit is %s%% (the book was %s old)",
				Levels, d.Quantity.Round(8), ImpactText(in), limit, age)
		case in.ImpactPct.Decimal.GreaterThan(limit):
			reason = domain.DepthOverLimit
			message = fmt.Sprintf("at %s the impact going in is %s, over the limit of %s%% (the book was %s old)",
				d.Quantity.Round(8), ImpactText(in), limit, age)
		default:
			continue
		}
		out = append(out, domain.DepthIssue{ExchangeID: l.leg.ExchangeID, Side: l.side, Reason: reason, Message: message})
	}
	return out
}

// Describe says issues on one line, each with its venue and leg.
func Describe(issues []domain.DepthIssue) string {
	parts := make([]string, len(issues))
	for i, is := range issues {
		parts[i] = fmt.Sprintf("%s %s leg: %s", is.ExchangeID, is.Side, is.Message)
	}
	return strings.Join(parts, "; ")
}
