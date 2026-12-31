package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/fundinghistory"
	"github.com/zeroclap/gembo/internal/pkg/fundingtiming"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/pkg/rulefigures"
)

// positionView is a position as the list and show routes serve it: with how far
// each leg that holds something is from liquidation (issue #352).
type positionView struct {
	domain.Position
	LongRisk  *domain.LegRisk `json:"long_risk,omitempty"`
	ShortRisk *domain.LegRisk `json:"short_risk,omitempty"`

	// FundingTiming is what an open funding position is paid next, and how holding
	// through its next net charge compares with closing before it (issue #366).
	FundingTiming *domain.FundingTiming `json:"funding_timing,omitempty"`
	// RecentPayments is what its contracts really paid lately, in the direction
	// held. The show route alone serves it.
	RecentPayments *domain.FundingRecent `json:"recent_payments,omitempty"`
}

// positionViews judges the legs of positions against the venues' figures and the
// quotes as they are now, reading each quote once.
func (h *Handler) positionViews(ctx context.Context, positions []domain.Position) []positionView {
	now := time.Now().UTC()
	quotes := map[[2]string]*domain.Ticker{}
	quote := func(exchangeID, symbol string) *domain.Ticker {
		key := [2]string{exchangeID, symbol}
		if t, read := quotes[key]; read {
			return t
		}
		// A quote that cannot be read or used leaves the venue's mark.
		t, err := h.store.GetTicker(ctx, exchangeID, symbol)
		if err != nil || t == nil || t.CheckUsable(now, h.quality) != nil {
			t = nil
		}
		quotes[key] = t
		return t
	}

	views := make([]positionView, len(positions))
	for i := range positions {
		p := positions[i]
		views[i].Position = p
		if p.Status == domain.PositionStatusClosed {
			continue
		}
		judge := func(side string) *domain.LegRisk {
			leg := marginrisk.LegOf(&p, side)
			if !leg.Held.BaseQty.IsPositive() {
				return nil
			}
			if t := quote(leg.ExchangeID, p.Symbol); t != nil {
				leg.Quoted(t)
			}
			risk := marginrisk.Judge(leg.Leg, now)
			return &risk
		}
		views[i].LongRisk, views[i].ShortRisk = judge("long"), judge("short")
		if timedFunding(&p) {
			timing := h.fundingTiming(ctx, &p, now)
			views[i].FundingTiming = &timing
		}
	}
	return views
}

// timedFunding reports whether a position earns funding that can be left: a
// funding one that is open and holds both legs.
func timedFunding(p *domain.Position) bool {
	return p.ArbitrageType != domain.ArbitrageTypeSpread &&
		(p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen) &&
		p.LongFilledBaseQty.IsPositive() && p.ShortFilledBaseQty.IsPositive()
}

// fundingTiming works out the payments ahead of a position in the direction it is
// held, from the funding rates, quotes and fees as they are now. The percentages
// take the two legs to be of one size, which an open position's are.
func (h *Handler) fundingTiming(ctx context.Context, p *domain.Position, now time.Time) domain.FundingTiming {
	pair := rulefigures.Read(ctx, h.store, h.quality, now, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	long, short := fundingtiming.LegOfRate(pair.Long.Funding), fundingtiming.LegOfRate(pair.Short.Funding)
	long.Notional, short.Notional = p.LongNotional.Abs(), p.ShortNotional.Abs()

	var costs fundingtiming.Costs
	if pair.Long.Market != nil && pair.Short.Market != nil {
		if fees, ok := domain.RoundTripFeesPct(*pair.Long.Market, *pair.Short.Market); ok {
			costs.FeesPct = decimal.NewNullDecimal(fees)
		}
	}
	if in, out, why := pair.Prices(domain.WorkEntry); why == "" {
		if entry := domain.SpreadInOf(in, out); entry.Valid {
			exit := domain.ExitSpreadOf(pair.Long.Ticker.Bid, pair.Short.Ticker.Ask)
			if rt := domain.BookRoundTrip(entry.Decimal, exit); rt.Valid {
				costs.BookPct = decimal.NewNullDecimal(rt.Decimal.Neg())
			}
		}
	}
	return fundingtiming.Exit(long, short, costs, now)
}

// recentPayments is what the two contracts of a position paid lately, whether or
// not it was held then. It is nil when the history cannot be read, which does not
// keep the position from being shown.
func (h *Handler) recentPayments(ctx context.Context, p *domain.Position) *domain.FundingRecent {
	now := time.Now().UTC()
	pair := rulefigures.Read(ctx, h.store, h.quality, now, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	legOf := func(l rulefigures.Leg) domain.ArbitrageLeg {
		leg := domain.ArbitrageLeg{ExchangeID: l.Venue}
		if l.Funding != nil {
			leg.IntervalHours, leg.NextFundingAt = l.Funding.IntervalHours, l.Funding.NextFundingTime
		}
		return leg
	}
	long, short, err := h.paidLegs(ctx, p.Symbol, legOf(pair.Long), legOf(pair.Short))
	if err != nil {
		slog.Warn("read the funding history of a position", "position_id", p.ID, "error", err)
		return nil
	}
	recent := fundinghistory.Recent(long, short, now)
	return &recent
}
