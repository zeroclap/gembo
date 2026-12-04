package orderguard

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

// Positions is where the guard reads what Gembo holds open.
type Positions interface {
	ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error)
}

// Prices is where the guard reads what a venue's contract is worth.
type Prices interface {
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
}

// activeStatuses are the positions that hold, or may hold, exposure. A pending
// one holds none yet and is checked when it is opened.
var activeStatuses = []domain.PositionStatus{
	domain.PositionStatusOpening,
	domain.PositionStatusOpen,
	domain.PositionStatusPartiallyOpen,
	domain.PositionStatusClosing,
}

func activePositions(ctx context.Context, positions Positions) ([]domain.Position, error) {
	return positions.ListPositions(ctx, domain.PositionFilter{Status: slices.Clone(activeStatuses)})
}

type positionLeg struct {
	venue    string
	baseQty  decimal.Decimal
	entryPrc decimal.Decimal
}

// heldLegs returns what each leg of a position holds, in base asset units.
func heldLegs(p *domain.Position) map[string]positionLeg {
	held := func(filledBase, filled, contractSize decimal.Decimal) decimal.Decimal {
		if filledBase.IsPositive() {
			return filledBase
		}
		if !contractSize.IsPositive() {
			contractSize = decimal.NewFromInt(1)
		}
		return filled.Mul(contractSize)
	}
	return map[string]positionLeg{
		"long": {
			venue:    p.LongExchangeID,
			baseQty:  held(p.LongFilledBaseQty, p.LongFilledQty, p.LongContractSize),
			entryPrc: p.LongEntryPrice,
		},
		"short": {
			venue:    p.ShortExchangeID,
			baseQty:  held(p.ShortFilledBaseQty, p.ShortFilledQty, p.ShortContractSize),
			entryPrc: p.ShortEntryPrice,
		},
	}
}

// exposure is the notional that the positions hold on each venue. unpriced
// lists, per venue, the symbols that could not be valued.
func exposure(ctx context.Context, prices Prices, positions []domain.Position) (byVenue map[string]decimal.Decimal, unpriced map[string][]string) {
	byVenue = make(map[string]decimal.Decimal)
	unpriced = make(map[string][]string)
	for i := range positions {
		p := &positions[i]
		for _, leg := range heldLegs(p) {
			qty := leg.baseQty
			// A position being opened may have filled more than is recorded.
			if p.Status == domain.PositionStatusOpening {
				qty = decimal.Max(qty, p.RequestedBaseQty)
			}
			if !qty.IsPositive() {
				continue
			}
			price := leg.entryPrc
			if t, err := prices.GetTicker(ctx, leg.venue, p.Symbol); err == nil {
				if now := ordersize.PriceOf(t); now.IsPositive() {
					price = now
				}
			}
			if !price.IsPositive() {
				unpriced[leg.venue] = append(unpriced[leg.venue], p.Symbol)
				continue
			}
			byVenue[leg.venue] = byVenue[leg.venue].Add(qty.Mul(price))
		}
	}
	return byVenue, unpriced
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Usage is how much of the caps is in use.
type Usage struct {
	OpenPositions      int                        `json:"open_positions"`
	VenueGrossNotional map[string]decimal.Decimal `json:"venue_gross_notional_usd"`
	RealizedPnLToday   decimal.Decimal            `json:"realized_pnl_today_usd"`
	// Unpriced lists the venue and symbol of exposure that could not be valued
	// and so is not in VenueGrossNotional.
	Unpriced []string `json:"unpriced,omitempty"`
}

// CurrentUsage measures usage the way Approve does.
func CurrentUsage(ctx context.Context, state State, positions Positions, prices Prices, now time.Time) (Usage, error) {
	active, err := activePositions(ctx, positions)
	if err != nil {
		return Usage{}, fmt.Errorf("list active positions: %w", err)
	}
	pnl, err := state.RealizedPnLSince(ctx, startOfDay(now))
	if err != nil {
		return Usage{}, fmt.Errorf("read realized pnl: %w", err)
	}
	byVenue, unpriced := exposure(ctx, prices, active)
	u := Usage{OpenPositions: len(active), VenueGrossNotional: byVenue, RealizedPnLToday: pnl}
	for venue, symbols := range unpriced {
		for _, s := range symbols {
			u.Unpriced = append(u.Unpriced, venue+" "+s)
		}
	}
	slices.Sort(u.Unpriced)
	return u, nil
}
