package api

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
)

// positionView is a position as the list and show routes serve it: with how far
// each leg that holds something is from liquidation (issue #352).
type positionView struct {
	domain.Position
	LongRisk  *domain.LegRisk `json:"long_risk,omitempty"`
	ShortRisk *domain.LegRisk `json:"short_risk,omitempty"`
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
	}
	return views
}
