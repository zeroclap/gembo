// Package guardusage measures what the order guard's caps are held against: the
// positions held, their notional on each venue and the day's realized P&L.
//
// Every figure is over all users. The guard judges a request by them, and staff
// read them through the admin API; a user is never shown one (issue #398). It is
// apart from internal/pkg/orderguard so that admin-api reads the same figures
// without linking the venue adapters.
package guardusage

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

// Positions is where what Gembo holds open is read.
type Positions interface {
	ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error)
}

// Prices is where what a venue's contract is worth is read.
type Prices interface {
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
}

// Realized is where the price P&L of reduce-only fills is read.
type Realized interface {
	RealizedPnLSince(ctx context.Context, since time.Time) (decimal.Decimal, error)
}

// activeStatuses are the positions that hold, or may hold, exposure. A pending
// one holds none yet and is checked when it is opened.
var activeStatuses = []domain.PositionStatus{
	domain.PositionStatusOpening,
	domain.PositionStatusOpen,
	domain.PositionStatusPartiallyOpen,
	domain.PositionStatusClosing,
}

// Active returns the positions of every user that hold, or may hold, exposure.
func Active(ctx context.Context, positions Positions) ([]domain.Position, error) {
	return positions.ListPositions(ctx, domain.PositionFilter{Status: slices.Clone(activeStatuses)})
}

// Leg is what one leg of a position holds.
type Leg struct {
	Venue string
	// BaseQty is in base asset units.
	BaseQty    decimal.Decimal
	EntryPrice decimal.Decimal
}

// Held returns what each leg of a position holds, under "long" and "short".
func Held(p *domain.Position) map[string]Leg {
	held := func(filledBase, filled, contractSize decimal.Decimal) decimal.Decimal {
		if filledBase.IsPositive() {
			return filledBase
		}
		if !contractSize.IsPositive() {
			contractSize = decimal.NewFromInt(1)
		}
		return filled.Mul(contractSize)
	}
	return map[string]Leg{
		"long": {
			Venue:      p.LongExchangeID,
			BaseQty:    held(p.LongFilledBaseQty, p.LongFilledQty, p.LongContractSize),
			EntryPrice: p.LongEntryPrice,
		},
		"short": {
			Venue:      p.ShortExchangeID,
			BaseQty:    held(p.ShortFilledBaseQty, p.ShortFilledQty, p.ShortContractSize),
			EntryPrice: p.ShortEntryPrice,
		},
	}
}

// Exposure is the notional that the positions hold on each venue, at the ticker
// price, else at the entry price. unpriced lists, per venue, the symbols that
// could not be valued.
func Exposure(ctx context.Context, prices Prices, positions []domain.Position) (byVenue map[string]decimal.Decimal, unpriced map[string][]string) {
	byVenue = make(map[string]decimal.Decimal)
	unpriced = make(map[string][]string)
	for i := range positions {
		p := &positions[i]
		for _, leg := range Held(p) {
			qty := leg.BaseQty
			// A position being opened may have filled more than is recorded.
			if p.Status == domain.PositionStatusOpening {
				qty = decimal.Max(qty, p.RequestedBaseQty)
			}
			if !qty.IsPositive() {
				continue
			}
			price := leg.EntryPrice
			if t, err := prices.GetTicker(ctx, leg.Venue, p.Symbol); err == nil {
				if now := ordersize.PriceOf(t); now.IsPositive() {
					price = now
				}
			}
			if !price.IsPositive() {
				unpriced[leg.Venue] = append(unpriced[leg.Venue], p.Symbol)
				continue
			}
			byVenue[leg.Venue] = byVenue[leg.Venue].Add(qty.Mul(price))
		}
	}
	return byVenue, unpriced
}

// StartOfDay is the start of t's UTC day, which the daily loss is counted from.
func StartOfDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Usage is how much of the caps is in use, over all users.
type Usage struct {
	OpenPositions      int                        `json:"open_positions"`
	VenueGrossNotional map[string]decimal.Decimal `json:"venue_gross_notional_usd"`
	RealizedPnLToday   decimal.Decimal            `json:"realized_pnl_today_usd"`
	// Unpriced lists the venue and symbol of exposure that could not be valued
	// and so is not in VenueGrossNotional.
	Unpriced []string `json:"unpriced,omitempty"`
}

// Current measures usage the way the guard's approval does.
func Current(ctx context.Context, realized Realized, positions Positions, prices Prices, now time.Time) (Usage, error) {
	active, err := Active(ctx, positions)
	if err != nil {
		return Usage{}, fmt.Errorf("list active positions: %w", err)
	}
	pnl, err := realized.RealizedPnLSince(ctx, StartOfDay(now))
	if err != nil {
		return Usage{}, fmt.Errorf("read realized pnl: %w", err)
	}
	byVenue, unpriced := Exposure(ctx, prices, active)
	u := Usage{OpenPositions: len(active), VenueGrossNotional: byVenue, RealizedPnLToday: pnl}
	for venue, symbols := range unpriced {
		for _, s := range symbols {
			u.Unpriced = append(u.Unpriced, venue+" "+s)
		}
	}
	slices.Sort(u.Unpriced)
	return u, nil
}
