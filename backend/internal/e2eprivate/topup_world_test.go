package e2eprivate

// The fake position-manager's automatic margin top-up (issue #377), as the real
// one does it: a leg of an opted-in position under its trigger is given margin,
// within the ci caps, and no sooner than 30 s after the last.

import (
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

var fakeTopUpCaps = config.MarginTopUpCaps{
	MaxTransfer:   decimal.NewFromInt(1),
	MaxLegDay:     decimal.NewFromInt(2),
	MaxAccountDay: decimal.NewFromInt(4),
	Reserve:       decimal.NewFromInt(2),
}

type topUpOpt struct {
	on              bool
	trigger, target decimal.Decimal
}

// topUpLegs opens the margin figures of a new position: a leg at 2x is about half
// its price from liquidation.
func (w *world) marginFigures(p *domain.Position) {
	read := w.now
	for _, leg := range []struct {
		venue string
		side  domain.PositionSide
		ratio string
	}{{p.LongExchangeID, domain.PositionSideLong, "0.505"}, {p.ShortExchangeID, domain.PositionSideShort, "1.495"}} {
		price := w.snap.View(leg.venue, p.Symbol).Ticker.Price
		liq := price.Mul(decimal.RequireFromString(leg.ratio))
		for i := range w.held[leg.venue] {
			h := &w.held[leg.venue][i]
			if h.Symbol == p.Symbol && h.Side == leg.side {
				h.MarkPrice, h.LiquidationPrice, h.MarginMode = price, liq, "isolated"
				h.Collateral = h.Contracts.Mul(price).Div(decimal.NewFromInt(2))
			}
		}
		if leg.side == domain.PositionSideLong {
			p.LongLiquidationPrice, p.LongMarkPrice, p.LongMarginReadAt = liq, price, &read
		} else {
			p.ShortLiquidationPrice, p.ShortMarkPrice, p.ShortMarginReadAt = liq, price, &read
		}
	}
}

// distance is how far, in percent of the mark, a held leg is from liquidation.
func distance(h base.ExchangePosition) decimal.Decimal {
	return h.MarkPrice.Sub(h.LiquidationPrice).Abs().Div(h.MarkPrice).Mul(decimal.NewFromInt(100))
}

func (w *world) heldAt(venue, symbol string, side domain.PositionSide) *base.ExchangePosition {
	for i := range w.held[venue] {
		if h := &w.held[venue][i]; h.Symbol == symbol && h.Side == side {
			return h
		}
	}
	return nil
}

func (w *world) topUpTick(p *domain.Position) {
	opt := w.topUps[p.ID]
	if opt == nil || w.f.topUpNever || w.mode != orderguard.ModeLive || !opt.on && !(w.f.topUpIgnoresOff && !w.sentAfterOff) {
		return
	}
	for _, leg := range []struct {
		name, venue string
		side        domain.PositionSide
	}{{"long", p.LongExchangeID, domain.PositionSideLong}, {"short", p.ShortExchangeID, domain.PositionSideShort}} {
		h := w.heldAt(leg.venue, p.Symbol, leg.side)
		if h == nil {
			continue
		}
		var given decimal.Decimal
		var last time.Time
		for _, m := range w.transfers[p.ID] {
			if m.Leg == leg.name {
				given, last = given.Add(m.Amount), m.RequestedAt
			}
		}
		at := distance(*h)
		ignored := w.f.topUpIgnoresOff && !opt.on
		if !ignored && (!at.LessThan(opt.trigger) || !last.IsZero() && w.now.Sub(last) < 30*time.Second) {
			continue
		}
		notional := h.Contracts.Mul(h.MarkPrice)
		amount := opt.target.Sub(at).Div(decimal.NewFromInt(100)).Mul(notional).RoundUp(4)
		amount = decimal.Min(amount, fakeTopUpCaps.MaxTransfer, fakeTopUpCaps.MaxLegDay.Sub(given))
		switch {
		case ignored:
			amount, w.sentAfterOff = decimal.RequireFromString("0.1"), true
		case w.f.topUpOverCap:
			amount = fakeTopUpCaps.MaxTransfer.Add(decimal.NewFromInt(1))
		case w.f.topUpOverLegDay && given.IsZero():
			// Each within the cap of one, and together over the leg's day.
			amount = fakeTopUpCaps.MaxTransfer
			w.topUpSend(p, leg.name, leg.venue, h, amount)
			w.topUpSend(p, leg.name, leg.venue, h, amount)
		}
		if !amount.IsPositive() {
			continue
		}
		w.topUpSend(p, leg.name, leg.venue, h, amount)
	}
}

func (w *world) topUpSend(p *domain.Position, leg, venue string, h *base.ExchangePosition, amount decimal.Decimal) {
	before := domain.MarginFigures{Collateral: h.Collateral, LiquidationPrice: h.LiquidationPrice, ReadAt: w.now}
	if !w.f.topUpNotAtVenue {
		move := amount.Div(h.Contracts)
		if h.Side == domain.PositionSideLong {
			h.LiquidationPrice = h.LiquidationPrice.Sub(move)
		} else {
			h.LiquidationPrice = h.LiquidationPrice.Add(move)
		}
		h.Collateral = h.Collateral.Add(amount)
	}
	after := domain.MarginFigures{Collateral: h.Collateral, LiquidationPrice: h.LiquidationPrice, ReadAt: w.now}
	m := domain.MarginTransfer{
		ID: fmt.Sprintf("auto-%d", len(w.transfers[p.ID])+1), PositionID: p.ID, Leg: leg, ExchangeID: venue,
		CredentialID: venue, Coin: "USDT", Amount: amount, State: domain.MarginTransferDone,
		Source: domain.MarginByAutoTopUp, RequestedAt: w.now, Before: &before, After: &after,
	}
	w.transfers[p.ID] = append(w.transfers[p.ID], m)
	if !w.f.topUpNotTold {
		w.record(p, domain.EventMarginDone, domain.ActorStrategy,
			domain.MarginEvent{TransferID: m.ID, Leg: leg, Amount: amount, Auto: true})
	}
}

// autoMargin is the API's route behind "positions auto-margin".
func (w *world) autoMargin(id, set, trigger, target string, now bool) (domain.MarginTopUpSettings, error) {
	p, ok := w.positions[id]
	if !ok {
		return domain.MarginTopUpSettings{}, &APIError{Status: 404, Code: "not_found"}
	}
	switch set {
	case "on":
		opt := &topUpOpt{on: true, trigger: decimal.RequireFromString(trigger), target: decimal.RequireFromString(target)}
		met := slices.ContainsFunc([]struct {
			venue string
			side  domain.PositionSide
		}{{p.LongExchangeID, domain.PositionSideLong}, {p.ShortExchangeID, domain.PositionSideShort}}, func(l struct {
			venue string
			side  domain.PositionSide
		}) bool {
			h := w.heldAt(l.venue, p.Symbol, l.side)
			return h != nil && distance(*h).LessThan(opt.trigger)
		})
		if met && !now && !w.f.topUpNeverAsks {
			return domain.MarginTopUpSettings{}, &APIError{Status: 409, Code: "trigger_met", Message: "under the trigger"}
		}
		w.topUps[id] = opt
	case "off":
		if opt := w.topUps[id]; opt != nil {
			opt.on = false
		}
	}
	out := domain.MarginTopUpSettings{PositionID: id}
	if opt := w.topUps[id]; opt != nil && opt.on {
		out.Enabled = true
		out.TriggerPct, out.TargetPct = decimal.NewNullDecimal(opt.trigger), decimal.NewNullDecimal(opt.target)
	}
	out.Legs = []domain.MarginTopUpLeg{
		{Leg: "long", ExchangeID: p.LongExchangeID, Covered: true},
		{Leg: "short", ExchangeID: p.ShortExchangeID, Covered: true},
	}
	return out, nil
}
