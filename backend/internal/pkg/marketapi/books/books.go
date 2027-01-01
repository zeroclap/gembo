// Package books is the order book add-on of the market handlers (issue #393): it
// reads both venues' books of a pair for the request that asks, walks them at its
// size and throws them away, all under a budget of reads of each venue.
// internal/pkg/pairbooks reads them, and position-manager reads them the same way
// before each order.
//
// It is apart from internal/pkg/marketapi so that a program without it links no
// venue's code. Nothing here sends an order or uses a credential.
package books

import (
	"context"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
	"github.com/zeroclap/gembo/internal/pkg/pairbooks"
)

var _ marketapi.Books = Reader{}

// Reader reads the books of a pair for a program's requests.
type Reader struct {
	// Markets is where a market's contract size is read from.
	Markets pairbooks.Markets
	// Venue is the book reader of a venue, and false when it has none.
	Venue func(exchangeID string) (base.DepthReader, bool)
	// Quality says which books are too old to use.
	Quality domain.QualityPolicy
	// Budget is what the reads are under, one for a program: it is what keeps a
	// script that loops over pairs from spending the collectors' share of a
	// venue's limit.
	Budget *Budget
}

// Read reads both legs' books for a request, against the budget. The error is a
// *marketapi.Busy when the budget refuses the read, and otherwise the market
// store's.
func (r Reader) Read(ctx context.Context, symbol, longID, shortID string) (*pairbooks.Books, []domain.DepthIssue, error) {
	return pairbooks.Source{
		Markets: r.Markets,
		Reader:  r.Venue,
		Quality: r.Quality,
		Allow: func(longID, shortID string) error {
			if venue, wait := r.Budget.Take(longID, shortID); venue != "" {
				return &marketapi.Busy{Venue: venue, Wait: wait}
			}
			return nil
		},
	}.Read(ctx, symbol, longID, shortID)
}

// Depth is the depth of one simulated size. A size of zero buys nothing, so
// nothing is read. The issues say why the costs that need the books cannot be
// given: that they could not be used, or that a leg's levels do not hold the
// size.
func (r Reader) Depth(
	ctx context.Context, symbol, longID, shortID string, qty decimal.Decimal,
) (*domain.PairDepth, []domain.DepthIssue, error) {
	if !qty.IsPositive() {
		return nil, []domain.DepthIssue{}, nil
	}
	read, issues, err := r.Read(ctx, symbol, longID, shortID)
	if err != nil || read == nil {
		return nil, issues, err
	}
	d, err := read.Walk(qty)
	if err != nil {
		return nil, nil, err
	}
	for _, leg := range []struct {
		side  domain.PositionSide
		depth domain.LegDepth
	}{{domain.PositionSideLong, d.Long}, {domain.PositionSideShort, d.Short}} {
		for _, way := range []struct {
			name string
			fill domain.DepthFill
		}{{"going in", leg.depth.In}, {"coming out", leg.depth.Out}} {
			if !way.fill.Exhausted {
				continue
			}
			issues = append(issues, domain.DepthIssue{
				ExchangeID: leg.depth.ExchangeID, Side: leg.side, Reason: domain.DepthNotEnoughDepth,
				Message: fmt.Sprintf("%s, the %d levels read hold less than %s: the impact is %s",
					way.name, pairbooks.Levels, qty.Round(8), pairbooks.ImpactText(way.fill)),
			})
		}
	}
	return d, issues, nil
}
