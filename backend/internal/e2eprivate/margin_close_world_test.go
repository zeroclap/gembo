package e2eprivate

// The fake position-manager's closing in time (issue #379), as the real one does
// it: an opted-in position with a leg at its level is closed, both legs, under
// liquidation_risk.

import (
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// nearest is the distance of the held leg of p that is nearest liquidation.
func (w *world) nearest(p *domain.Position) (decimal.Decimal, bool) {
	var out decimal.Decimal
	found := false
	for _, leg := range []struct {
		venue string
		side  domain.PositionSide
	}{{p.LongExchangeID, domain.PositionSideLong}, {p.ShortExchangeID, domain.PositionSideShort}} {
		if h := w.heldAt(leg.venue, p.Symbol, leg.side); h != nil && (!found || distance(*h).LessThan(out)) {
			out, found = distance(*h), true
		}
	}
	return out, found
}

// marginCloseTick closes a position that is due, and reports whether it did.
func (w *world) marginCloseTick(p *domain.Position) bool {
	level, on := w.closeLevels[p.ID]
	if !on || w.f.closeNever || w.f.closeSwitchedOff || w.mode != orderguard.ModeLive {
		return false
	}
	at, held := w.nearest(p)
	if !held || at.GreaterThan(level) {
		return false
	}
	reason := domain.CloseReasonLiquidationRisk
	if w.f.closeWrongReason {
		reason = domain.CloseReasonNormal
	}
	snapshot := &domain.ExitSnapshot{TakenAt: w.now, Source: domain.ExitInHand}
	if !w.f.closeNoTrigger {
		snapshot.Trigger = &domain.ExitTrigger{Rule: domain.TriggerLiquidationRisk, Observed: at, Threshold: level}
	}
	p.Status = domain.PositionStatusClosing
	w.record(p, domain.EventCloseRequested, domain.ActorStrategy, domain.CloseRequestedEvent{Reason: reason, Exit: snapshot})
	w.finishClose(p, reason, true)
	return true
}

// marginClose is the API's route behind "positions margin-close".
func (w *world) marginClose(id, set, trigger string, now bool) (domain.MarginCloseSettings, error) {
	p, ok := w.positions[id]
	if !ok {
		return domain.MarginCloseSettings{}, &APIError{Status: 404, Code: "not_found"}
	}
	switch set {
	case "on":
		level := decimal.RequireFromString(trigger)
		if at, held := w.nearest(p); held && !at.GreaterThan(level) && !now && !w.f.closeNeverAsks {
			return domain.MarginCloseSettings{}, &APIError{Status: 409, Code: "close_met", Message: "at the level"}
		}
		w.closeLevels[id] = level
	case "off":
		delete(w.closeLevels, id)
	}
	out := domain.MarginCloseSettings{PositionID: id}
	if level, on := w.closeLevels[id]; on {
		out.Enabled, out.ClosePct = true, decimal.NewNullDecimal(level)
	}
	return out, nil
}
