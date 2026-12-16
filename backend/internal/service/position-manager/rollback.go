package positionmanager

// What an open that did not complete leaves behind. A leg that went through on
// its own is closed again, and whatever a venue may still hold afterwards stays
// on a position that is still held (see close.go for why), never on a failed one.

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// openNotUndoneNote starts the message that such a position carries.
const openNotUndoneNote = "open failed and was not undone: "

// openLeg is one leg of an open, or of one step of it, that did not complete.
type openLeg struct {
	exch  base.PrivateExchange
	order *domain.ExchangeOrder // the record of the order that was to open it
}

// legHolding is what such an order left on its leg.
type legHolding struct {
	contracts decimal.Decimal
	entry     decimal.Decimal
	fees      decimal.Decimal
	unknown   error // why contracts is only what was ordered
}

// held reports whether a venue said that the leg holds something.
func (h legHolding) held() bool { return h.unknown == nil && h.contracts.IsPositive() }

// attemptRollback closes a leg that was opened when the other was not. Two legs
// that both hold something without either order having filled are left, as they
// hedge each other. It returns what the legs may still hold, to be put on the
// position, the events of what it did, for the write that ends the open, and why
// what is held is not nothing.
//
// A leg whose order was accepted and never finished is asked about at its venue,
// as are both legs when neither is known to hold anything: a call that failed may
// still have reached the venue (issue #67). A venue that cannot answer leaves
// the leg counted as holding what was ordered.
func (t *Trader) attemptRollback(ctx context.Context, p *domain.Position, long, short *openLeg) ([]legFill, []domain.DealEvent, error) {
	legs := [2]*openLeg{long, short}
	var has [2]legHolding
	for i, l := range legs {
		o := l.order
		switch {
		case orderSettled(o):
			has[i] = legHolding{contracts: o.FilledQty, entry: o.AveragePrice, fees: o.FeeCost}
		case o.ExchangeOrderID != "":
			has[i] = t.askVenue(ctx, p, l)
		}
	}
	if !has[0].held() && !has[1].held() {
		for i, l := range legs {
			if l.order.ExchangeOrderID == "" {
				has[i] = t.askVenue(ctx, p, l)
			}
		}
	}

	longFilled, shortFilled := long.order.Status == "closed", short.order.Status == "closed"
	undo := -1
	switch {
	case longFilled && !shortFilled:
		undo = 0
	case shortFilled && !longFilled:
		undo = 1
	case has[0].held() && !has[1].held():
		undo = 0
	case has[1].held() && !has[0].held():
		undo = 1
	}

	var problems []error
	if undo >= 0 && has[undo].contracts.IsPositive() {
		l := legs[undo]
		t.logger.Warn("rolling back a leg", "position_id", p.ID, "leg", l.order.Leg,
			"exchange", l.exch.ID(), "contracts", has[undo].contracts)
		left, err := t.unwind(ctx, p, l.order.Leg, l.exch, has[undo].contracts, has[undo].entry)
		has[undo].contracts = left
		if err != nil {
			problems = append(problems, fmt.Errorf("rollback: %w", err))
		}
	}

	var (
		left   []legFill
		events []domain.DealEvent
	)
	for i, l := range legs {
		h := has[i]
		if !h.contracts.IsPositive() {
			if i == undo {
				events = append(events, t.rollbackEvent(ctx, p, l.order.Leg, domain.RollbackClosed, nil))
			}
			continue
		}
		leg := l.order.Leg
		events = append(events, t.rollbackEvent(ctx, p, leg, domain.RollbackHeld, h.unknown))
		if h.unknown != nil {
			problems = append(problems, fmt.Errorf("the %s leg may be held, check %s: %w", leg, l.order.ExchangeID, h.unknown))
		}
		left = append(left, heldFill(p, leg, h.contracts, h.entry, h.fees))
	}
	if len(left) == 0 {
		return nil, events, nil
	}
	err := inOneLine(problems...)
	t.logger.Error("open not undone: a venue may still hold part of it", "position_id", p.ID, "error", err)
	return left, events, err
}

// inOneLine joins errors into one that reads on a single line, for a position's
// message. A nil error is left out.
func inOneLine(errs ...error) error {
	var out error
	for _, err := range errs {
		switch {
		case err == nil:
		case out == nil:
			out = err
		default:
			out = fmt.Errorf("%w; %w", out, err)
		}
	}
	return out
}

// orderSettled reports whether the venue said what became of an order.
func orderSettled(o *domain.ExchangeOrder) bool {
	switch o.Status {
	case "closed": // filled; a reply without the quantity says nothing
		return o.FilledQty.IsPositive()
	case "canceled", "cancelled", "expired", "rejected":
		return true
	}
	return false
}

// askVenue is what the venue holds of what one open order asked for.
func (t *Trader) askVenue(ctx context.Context, p *domain.Position, l *openLeg) legHolding {
	contracts, entry, err := t.unclaimed(ctx, p, l.order.Leg, l.exch)
	if err != nil {
		return legHolding{contracts: l.order.RequestedQty, unknown: err}
	}
	return legHolding{contracts: decimal.Min(contracts, l.order.RequestedQty), entry: entry}
}

// unclaimed is what the venue holds on a leg's side beyond what the user's other
// held positions record there. A venue nets a symbol, so what it reports may be
// theirs.
func (t *Trader) unclaimed(ctx context.Context, p *domain.Position, leg string, exch base.PrivateExchange) (contracts, entry decimal.Decimal, err error) {
	pos, err := exch.FetchPosition(ctx, p.Symbol)
	if err != nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("fetch position: %w", err)
	}
	opposite := domain.PositionSideShort
	if leg == "short" {
		opposite = domain.PositionSideLong
	}
	if pos == nil || !pos.Contracts.IsPositive() || pos.Side == opposite {
		return decimal.Zero, decimal.Zero, nil
	}
	others, err := t.store.ListPositions(ctx, domain.PositionFilter{
		UserID: p.UserID,
		Symbol: p.Symbol,
		Status: []domain.PositionStatus{
			domain.PositionStatusOpening, domain.PositionStatusOpen,
			domain.PositionStatusPartiallyOpen, domain.PositionStatusClosing,
		},
	})
	if err != nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("list positions: %w", err)
	}
	account := func(q *domain.Position) [2]string {
		if leg == "long" {
			return [2]string{q.LongExchangeID, q.LongCredentialID}
		}
		return [2]string{q.ShortExchangeID, q.ShortCredentialID}
	}
	contracts = pos.Contracts
	for i := range others {
		if o := &others[i]; o.ID != p.ID && account(o) == account(p) {
			contracts = contracts.Sub(legContracts(o, leg))
		}
	}
	return decimal.Max(decimal.Zero, contracts), pos.EntryPrice, nil
}

// unwind closes contracts that an open left on a leg, and returns what is still
// there. entry is the price they were opened at.
func (t *Trader) unwind(ctx context.Context, p *domain.Position, leg string, exch base.PrivateExchange, contracts, entry decimal.Decimal) (decimal.Decimal, error) {
	l := &closeLeg{name: leg, exch: exch, record: orderIntent(p, leg, "close", contracts)}
	// Stored with its client order ID before it is sent (issue #67): an order that
	// cannot be asked for afterwards is not sent, and the leg stays where it is.
	if err := t.storeOrder(ctx, &l.record); err != nil {
		t.logger.Error("create rollback order record", "position_id", p.ID, "leg", leg, "error", err)
		return contracts, fmt.Errorf("create %s rollback order record: %w", leg, err)
	}
	t.sendClose(ctx, p, l)
	if l.fill != nil {
		t.recordRealized(ctx, p, leg, entry, l.fill)
		return decimal.Zero, nil
	}
	if l.record.FilledQty.IsPositive() {
		t.recordRealized(ctx, p, leg, entry, &l.record)
	}
	return decimal.Max(decimal.Zero, contracts.Sub(l.record.FilledQty)), l.err
}

// heldFill is contracts a leg holds, as the fill that put them there.
func heldFill(p *domain.Position, leg string, contracts, entry, fees decimal.Decimal) legFill {
	return legFill{leg: leg, increase: true, order: &domain.ExchangeOrder{
		FilledQty:    contracts,
		AveragePrice: entry,
		Cost:         entry.Mul(contractsToBaseQty(contracts, legContractSize(p, leg))),
		FeeCost:      fees,
	}}
}

// keepHeld records a position whose open did not complete with what a venue may
// still hold, so that it counts against the order guard's caps and can be
// closed. Like a failed close, it is not sent again by anything but an operator.
// events are what led to it.
func (t *Trader) keepHeld(ctx context.Context, p *domain.Position, left []legFill, cause error, events ...domain.DealEvent) error {
	for _, f := range left {
		applyFill(p, f)
	}
	now := time.Now().UTC()
	p.OpenedAt = &now
	p.Status = heldStatus(p)
	p.CloseReason = domain.CloseReasonFailed
	p.ErrorMessage = openNotUndoneNote + cause.Error()
	events = append(events, t.event(ctx, p, domain.EventOpened,
		domain.OpenedEvent{Status: p.Status, StepsCompleted: p.StepsCompleted}))
	t.persistAndPublish(ctx, p, events...)
	return cause
}
