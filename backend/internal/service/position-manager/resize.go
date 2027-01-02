package positionmanager

// Size changes and margin transfers of open positions. The api validates a
// request and signals it; the calls are made here, because position-manager is
// the one process that sends orders (issue #66).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// holdPosition keeps the position reactor off a position while its size is being
// changed: the fills of one leg would otherwise look like a partial close, and
// be "rebalanced" on top of the other leg's own order.
func (t *Trader) holdPosition(id string) (release func()) {
	// Taking reactMu waits out the event the reactor is handling now.
	t.reactMu.Lock()
	t.held.Store(id, true)
	t.reactMu.Unlock()
	return func() { t.held.Delete(id) }
}

func (t *Trader) openPosition(ctx context.Context, userID, id string) (*domain.Position, error) {
	p, err := t.store.GetPosition(ctx, userID, id)
	if err != nil {
		return nil, fmt.Errorf("get position: %w", err)
	}
	if p == nil {
		return nil, fmt.Errorf("position %s not found", id)
	}
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		return nil, fmt.Errorf("position %s is %s, not open", id, p.Status)
	}
	return p, nil
}

// legFill is one order that filled, and whether it added to the leg. record is
// its stored order, when the fill is to be marked applied.
type legFill struct {
	leg      string
	increase bool
	order    *domain.ExchangeOrder
	record   *domain.ExchangeOrder
}

// appliedOrders is the ids of the records that leave nothing more to add to the
// position once fills are written: those whose fill is one of them, and those
// whose result is known and filled nothing.
func appliedOrders(fills []legFill, records []*domain.ExchangeOrder) []string {
	var ids []string
	for _, r := range records {
		if r.ID == "" {
			continue
		}
		added := slices.ContainsFunc(fills, func(f legFill) bool { return f.record == r })
		if added || (!unresolved(r.Status) && !r.FilledQty.IsPositive()) {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// resizeLeg is one leg's part of a size change.
type resizeLeg struct {
	name      string
	exch      base.PrivateExchange
	contracts decimal.Decimal
	record    domain.ExchangeOrder
	filled    *domain.ExchangeOrder
	err       error
}

// executeResize increases or reduces both legs of an open position by the same
// base quantity.
func (t *Trader) executeResize(ctx context.Context, userID string, sig domain.PositionSizeSignal) error {
	ctx = orderguard.WithPath(ctx, orderguard.PathOperator)
	release := t.holdPosition(sig.PositionID)
	defer release()

	p, err := t.openPosition(ctx, userID, sig.PositionID)
	if err != nil {
		return err
	}
	increase := sig.Action == domain.SizeActionIncrease
	if !increase && sig.Action != domain.SizeActionReduce {
		return fmt.Errorf("unknown size action %q", sig.Action)
	}
	what := fmt.Sprintf(domain.SizeChangeNote, sig.Action, sig.DeltaBaseQty)
	sizeEvent := func(kind domain.DealEventKind, cause string) domain.DealEvent {
		return t.event(ctx, p, kind, domain.SizeEvent{Action: sig.Action, BaseQty: sig.DeltaBaseQty, Error: cause})
	}
	// Nothing was sent: only what is said of it is written, so that a close asked
	// for meanwhile stands (issue #370).
	fail := func(err error) error {
		p.ErrorMessage = what + domain.ChangeFailedNote + err.Error()
		t.noteOnPosition(ctx, p, sizeEvent(domain.EventSizeFailed, err.Error()))
		return err
	}
	if !sig.DeltaBaseQty.IsPositive() {
		return fail(errors.New("the quantity must be positive"))
	}
	if !p.LongContractSize.IsPositive() || !p.ShortContractSize.IsPositive() {
		return fail(errors.New("the position has no contract size"))
	}
	if !increase && (sig.DeltaBaseQty.GreaterThan(legBaseQty(p, "long")) || sig.DeltaBaseQty.GreaterThan(legBaseQty(p, "short"))) {
		return fail(errors.New("it is more than the position holds"))
	}

	legs := []*resizeLeg{{name: "long"}, {name: "short"}}
	action := "open"
	if !increase {
		action = "close"
	}
	for _, l := range legs {
		if l.exch, err = t.tradingExchangeForLeg(ctx, p, l.name); err != nil {
			return fail(fmt.Errorf("%s exchange: %w", l.name, err))
		}
		l.contracts = baseQtyToContracts(sig.DeltaBaseQty, legContractSize(p, l.name))
		l.record = orderIntent(p, l.name, action, l.contracts)
		l.record.Unapplied = true
	}

	// The api checked the size when it was asked; the venues' limits and prices
	// may have moved since (issue #48).
	limits, err := t.loadOrderLimits(ctx, p, p.LongContractSize, p.ShortContractSize)
	if err != nil {
		return fail(fmt.Errorf("load order limits: %w", err))
	}
	if err := t.checkOrders(ctx, p, limits, sig.DeltaBaseQty); err != nil {
		return fail(err)
	}

	// Both legs are decided before either is sent.
	sendCtx := ctx
	if increase {
		sendCtx, err = t.guard.Approve(ctx, t.increaseRequest(p, legs...))
	} else {
		err = t.guard.AllowReduce(ctx)
	}
	if err != nil {
		failed := sizeEvent(domain.EventSizeFailed, "not sent: "+err.Error())
		if !t.recordRefusal(ctx, p, what, err, []domain.DealEvent{failed}, legs[0].record, legs[1].record) {
			// The position already says so; this request still gets its answer.
			t.appendEvents(ctx, failed)
		}
		return fmt.Errorf("%s not sent: %w", what, err)
	}

	for i, l := range legs {
		if err := t.storeOrder(ctx, &l.record); err != nil {
			for _, stored := range legs[:i] {
				t.markOrder(ctx, &stored.record, orderFailed)
			}
			return fail(fmt.Errorf("create %s order record: %w", l.name, err))
		}
	}

	// As in executeOpen, one leg failing must not cancel the other's context.
	var g errgroup.Group
	for _, l := range legs {
		g.Go(func() error {
			send := t.placeAndPoll
			if !increase {
				send = t.closeAndPoll
			}
			l.filled, l.err = send(sendCtx, l.exch, p.Symbol, l.record.Side, l.contracts,
				sig.DeltaBaseQty, l.record.ContractSize, &l.record)
			return nil
		})
	}
	_ = g.Wait()

	// What an order filled goes on the position, whether or not its leg went
	// through (issue #369).
	var fills []legFill
	for _, l := range legs {
		filled := l.filled
		if l.err != nil {
			filled = partFilled(&l.record)
		}
		if filled == nil {
			continue
		}
		fills = append(fills, legFill{leg: l.name, increase: increase, order: filled, record: &l.record})
		if !increase {
			t.recordRealized(ctx, p, l.name, legEntryPrice(p, l.name), filled)
		}
	}

	if legs[0].err == nil && legs[1].err == nil {
		p.ErrorMessage = ""
		delta := sig.DeltaBaseQty
		if !increase {
			delta = delta.Neg()
		}
		p.RequestedBaseQty = decimal.Max(decimal.Zero, p.RequestedBaseQty.Add(delta))
		if p.SizeType == domain.SizeTypeQuantity {
			p.RequestedSize = decimal.Max(decimal.Zero, p.RequestedSize.Add(delta))
		}
		return t.persistFills(ctx, userID, p, fills, []*domain.ExchangeOrder{&legs[0].record, &legs[1].record},
			sizeEvent(domain.EventSizeChanged, ""))
	}

	problems, undone, putBack := t.undoResize(ctx, p, increase, legs)
	fills = append(fills, undone...)
	longNet, shortNet := movedBy(p, fills)
	moved := !longNet.IsZero() || !shortNet.IsZero()
	followRequested(p, longNet, shortNet)
	said := strings.Join(problems, "; ")
	p.ErrorMessage = what + domain.ChangeFailedNote + said
	if moved && !strings.Contains(said, "the legs are unequal") &&
		!legBaseQty(p, "long").Add(longNet).Equal(legBaseQty(p, "short").Add(shortNet)) {
		p.ErrorMessage += unequalNote
	}
	events := t.unknownOrders(ctx, p, sentOrder{&legs[0].record, legs[0].err}, sentOrder{&legs[1].record, legs[1].err})
	// The size did change, which the figures of the deal read.
	if moved {
		changed := sizeMoved(longNet, shortNet)
		changed.Action = sig.Action
		events = append(events, t.event(ctx, p, domain.EventSizeChanged, changed))
	}
	events = append(events, sizeEvent(domain.EventSizeFailed, said))
	records := append([]*domain.ExchangeOrder{&legs[0].record, &legs[1].record}, putBack...)
	if err := t.persistFills(ctx, userID, p, fills, records, events...); err != nil {
		return err
	}
	return errors.New(p.ErrorMessage)
}

// partFilled is the record of an order that ended without filling in full and
// filled something: the venue said how much. It is nil for one that filled
// nothing, and for one whose result is not known, of which nothing is counted.
func partFilled(rec *domain.ExchangeOrder) *domain.ExchangeOrder {
	if unresolved(rec.Status) || !rec.FilledQty.IsPositive() {
		return nil
	}
	return rec
}

// increaseRequest asks for these legs to be added to.
func (t *Trader) increaseRequest(p *domain.Position, legs ...*resizeLeg) orderguard.Request {
	req := orderguard.Request{UserID: p.UserID, PositionID: p.ID, Symbol: p.Symbol, Leverage: t.resolveLeverage(p)}
	for _, l := range legs {
		venue, side := p.LongExchangeID, domain.OrderSideBuy
		if l.name == "short" {
			venue, side = p.ShortExchangeID, domain.OrderSideSell
		}
		req.Legs = append(req.Legs, orderguard.Leg{
			Name: l.name, Venue: venue, Side: side,
			ContractSize: legContractSize(p, l.name), Orders: []decimal.Decimal{l.contracts},
		})
	}
	return req
}

// undoResize puts back the leg that went through when the other did not. It says
// what went wrong, and returns the orders it filled. Undoing a reduction adds
// exposure, so the guard decides it like any increase: refused, the legs stay
// unequal and the position says so.
func (t *Trader) undoResize(ctx context.Context, p *domain.Position, increase bool, legs []*resizeLeg) (
	problems []string, fills []legFill, records []*domain.ExchangeOrder) {
	for _, l := range legs {
		if l.err == nil {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s leg: %v", l.name, l.err))
		switch {
		case isUnknown(l.err) || (l.record.ExchangeOrderID != "" && unresolved(l.record.Status)):
			problems = append(problems, fmt.Sprintf("the %s order may exist and its result is unknown: check the venue", l.name))
		case partFilled(&l.record) != nil:
			problems = append(problems, fmt.Sprintf("%s of the %s order filled and is on the position",
				contractsToBaseQty(l.record.FilledQty, l.record.ContractSize), l.name))
		}
	}
	for i, l := range legs {
		other := legs[1-i]
		// Only a leg that filled while the other was never accepted is undone: an
		// unknown result may have filled too.
		if l.err != nil || other.err == nil || other.record.ExchangeOrderID != "" || isUnknown(other.err) {
			continue
		}
		action, contracts := "close", l.filled.FilledQty
		if !increase {
			action = "open"
		}
		record := orderIntent(p, l.name, action, contracts)
		record.Unapplied = true
		records = append(records, &record)
		sendCtx, err := ctx, error(nil)
		send := t.closeAndPoll
		if increase {
			err = t.guard.AllowReduce(ctx)
		} else {
			send = t.placeAndPoll
			sendCtx, err = t.guard.Approve(ctx, t.increaseRequest(p, &resizeLeg{name: l.name, contracts: contracts}))
		}
		var filled *domain.ExchangeOrder
		if err == nil {
			if err = t.storeOrder(ctx, &record); err == nil {
				filled, err = send(sendCtx, l.exch, p.Symbol, record.Side, contracts,
					record.RequestedBaseQty, record.ContractSize, &record)
			}
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("the legs are unequal, the %s leg was not put back: %v", l.name, err))
			if filled = partFilled(&record); filled == nil {
				continue
			}
		} else {
			problems = append(problems, fmt.Sprintf("the %s leg was put back", l.name))
		}
		fills = append(fills, legFill{leg: l.name, increase: !increase, order: filled, record: &record})
		if increase {
			t.recordRealized(ctx, p, l.name, l.filled.AveragePrice, filled)
		}
	}
	return problems, fills, records
}

// applyFill moves a leg's recorded quantity, and its average entry price, by one
// filled order.
func applyFill(p *domain.Position, f legFill) {
	qty, baseQty, entry, cost, fees := &p.LongFilledQty, &p.LongFilledBaseQty, &p.LongEntryPrice, &p.LongEntryCost, &p.LongEntryFees
	if f.leg == "short" {
		qty, baseQty, entry, cost, fees = &p.ShortFilledQty, &p.ShortFilledBaseQty, &p.ShortEntryPrice, &p.ShortEntryCost, &p.ShortEntryFees
	}
	held := legBaseQty(p, f.leg)
	filled := contractsToBaseQty(f.order.FilledQty, legContractSize(p, f.leg))
	if !f.increase {
		*baseQty = decimal.Max(decimal.Zero, held.Sub(filled))
		*qty = decimal.Max(decimal.Zero, qty.Sub(f.order.FilledQty))
		return
	}
	total := held.Add(filled)
	if f.order.AveragePrice.IsPositive() && total.IsPositive() {
		switch {
		case held.IsZero():
			*entry = f.order.AveragePrice
		case entry.IsPositive():
			*entry = entry.Mul(held).Add(f.order.AveragePrice.Mul(filled)).Div(total)
		}
	}
	*baseQty = total
	*qty = qty.Add(f.order.FilledQty)
	*cost = cost.Add(f.order.Cost)
	*fees = fees.Add(f.order.FeeCost)
}

// persistFills writes a size change onto the position as it is now, so that what
// others changed while the orders were out is kept, with the events of it. The
// orders whose fills it adds, and those that filled nothing, are marked applied
// in the same transaction; the rest stay for the next start (issue #362).
func (t *Trader) persistFills(ctx context.Context, userID string, changed *domain.Position, fills []legFill,
	records []*domain.ExchangeOrder, events ...domain.DealEvent) error {
	ctx = context.WithoutCancel(ctx)
	p, err := t.store.GetPosition(ctx, userID, changed.ID)
	if err != nil || p == nil {
		return fmt.Errorf("reread position %s after its size change: %v", changed.ID, err)
	}
	// A store may hand back the very value that was changed.
	requestedBase, requested, note := changed.RequestedBaseQty, changed.RequestedSize, changed.ErrorMessage
	long, short := legBaseQty(p, "long"), legBaseQty(p, "short")
	for _, f := range fills {
		applyFill(p, f)
	}
	p.RequestedBaseQty, p.RequestedSize, p.ErrorMessage = requestedBase, requested, note
	// A change that failed may have left a leg holding less than was asked for.
	moved := !legBaseQty(p, "long").Equal(long) || !legBaseQty(p, "short").Equal(short)
	if note != "" && moved &&
		(p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen) {
		p.Status = heldStatus(p)
	}
	if err := t.store.ApplyFills(ctx, userID, p, appliedOrders(fills, records), events...); err != nil {
		t.logger.Error("update position", "position_id", p.ID, "error", err)
	}
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	return nil
}
