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
			leg := legOf(&p, side)
			if !leg.held.BaseQty.IsPositive() {
				return nil
			}
			if t := quote(leg.exchangeID, p.Symbol); t != nil {
				leg.quoted(t)
			}
			risk := marginrisk.Judge(leg.Leg, now)
			return &risk
		}
		views[i].LongRisk, views[i].ShortRisk = judge("long"), judge("short")
	}
	return views
}

// positionLeg is one leg of a position, as marginrisk judges it.
type positionLeg struct {
	marginrisk.Leg
	held                     marginrisk.Held
	exchangeID, credentialID string
	marginMode               string
}

// legOf is the long or short leg of a position, without its quote.
func legOf(p *domain.Position, side string) positionLeg {
	if side == "short" {
		return positionLeg{
			Leg: marginrisk.Leg{
				Side: side, LiquidationPrice: p.ShortLiquidationPrice, MarkPrice: p.ShortMarkPrice,
				ReadAt: p.ShortMarginReadAt,
			},
			held: marginrisk.Held{
				BaseQty: p.ShortFilledBaseQty, Collateral: p.ShortCollateral,
				MaintenanceMargin: p.ShortMaintenanceMargin, Notional: p.ShortNotional,
			},
			exchangeID: p.ShortExchangeID, credentialID: p.ShortCredentialID, marginMode: p.ShortMarginMode,
		}
	}
	return positionLeg{
		Leg: marginrisk.Leg{
			Side: side, LiquidationPrice: p.LongLiquidationPrice, MarkPrice: p.LongMarkPrice,
			ReadAt: p.LongMarginReadAt,
		},
		held: marginrisk.Held{
			BaseQty: p.LongFilledBaseQty, Collateral: p.LongCollateral,
			MaintenanceMargin: p.LongMaintenanceMargin, Notional: p.LongNotional,
		},
		exchangeID: p.LongExchangeID, credentialID: p.LongCredentialID, marginMode: p.LongMarginMode,
	}
}

// quoted puts the side of a quote that would close the leg on it.
func (l *positionLeg) quoted(t *domain.Ticker) {
	l.Quote = t.Bid
	if l.Side == "short" {
		l.Quote = t.Ask
	}
}

// cross says that the leg is on cross margin, which takes no margin of its own.
// WhiteBIT has no other.
func (l positionLeg) cross() bool { return l.marginMode == "cross" || l.exchangeID == "whitebit" }
