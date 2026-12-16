package positionmanager

// Size changes and margin transfers of open positions. The api validates a
// request and signals it; the calls are made here, because position-manager is
// the one process that sends orders (issue #66).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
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

// legFill is one order that filled, and whether it added to the leg.
type legFill struct {
	leg      string
	increase bool
	order    *domain.ExchangeOrder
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
	fail := func(err error) error {
		p.ErrorMessage = what + domain.ChangeFailedNote + err.Error()
		t.persistAndPublish(ctx, p, sizeEvent(domain.EventSizeFailed, err.Error()))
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

	for _, l := range legs {
		if err := t.storeOrder(ctx, &l.record); err != nil {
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

	var fills []legFill
	for _, l := range legs {
		if l.err == nil {
			fills = append(fills, legFill{leg: l.name, increase: increase, order: l.filled})
			if !increase {
				t.recordRealized(ctx, p, l.name, legEntryPrice(p, l.name), l.filled)
			}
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
		return t.persistFills(ctx, userID, p, fills, sizeEvent(domain.EventSizeChanged, ""))
	}

	problems, undone := t.undoResize(ctx, p, increase, legs)
	fills = append(fills, undone...)
	p.ErrorMessage = what + domain.ChangeFailedNote + strings.Join(problems, "; ")
	events := append(t.unknownOrders(ctx, p, sentOrder{&legs[0].record, legs[0].err}, sentOrder{&legs[1].record, legs[1].err}),
		sizeEvent(domain.EventSizeFailed, strings.Join(problems, "; ")))
	if err := t.persistFills(ctx, userID, p, fills, events...); err != nil {
		return err
	}
	return errors.New(p.ErrorMessage)
}

// increaseRequest asks for these legs to be added to.
func (t *Trader) increaseRequest(p *domain.Position, legs ...*resizeLeg) orderguard.Request {
	req := orderguard.Request{PositionID: p.ID, Symbol: p.Symbol, Leverage: t.resolveLeverage(p)}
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
func (t *Trader) undoResize(ctx context.Context, p *domain.Position, increase bool, legs []*resizeLeg) (problems []string, fills []legFill) {
	for _, l := range legs {
		if l.err == nil {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s leg: %v", l.name, l.err))
		if isUnknown(l.err) || l.record.ExchangeOrderID != "" {
			problems = append(problems, fmt.Sprintf("the %s order may exist and its result is unknown: check the venue", l.name))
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
			continue
		}
		problems = append(problems, fmt.Sprintf("the %s leg was put back", l.name))
		fills = append(fills, legFill{leg: l.name, increase: !increase, order: filled})
		if increase {
			t.recordRealized(ctx, p, l.name, l.filled.AveragePrice, filled)
		}
	}
	return problems, fills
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
// others changed while the orders were out is kept, with the events of it.
func (t *Trader) persistFills(ctx context.Context, userID string, changed *domain.Position, fills []legFill,
	events ...domain.DealEvent) error {
	ctx = context.WithoutCancel(ctx)
	p, err := t.store.GetPosition(ctx, userID, changed.ID)
	if err != nil || p == nil {
		return fmt.Errorf("reread position %s after its size change: %v", changed.ID, err)
	}
	// A store may hand back the very value that was changed.
	requestedBase, requested, note := changed.RequestedBaseQty, changed.RequestedSize, changed.ErrorMessage
	for _, f := range fills {
		applyFill(p, f)
	}
	p.RequestedBaseQty, p.RequestedSize, p.ErrorMessage = requestedBase, requested, note
	t.persistAndPublish(ctx, p, events...)
	return nil
}

// executeMargin moves isolated margin on one leg. The guard lets margin be added
// and refuses to remove it.
func (t *Trader) executeMargin(ctx context.Context, userID string, sig domain.PositionMarginSignal) error {
	ctx = orderguard.WithPath(ctx, orderguard.PathOperator)
	p, err := t.openPosition(ctx, userID, sig.PositionID)
	if err != nil {
		return err
	}
	side := domain.PositionSideLong
	switch sig.Leg {
	case "long":
	case "short":
		side = domain.PositionSideShort
	default:
		return fmt.Errorf("unknown leg %q", sig.Leg)
	}
	what := fmt.Sprintf(domain.MarginTransferNote, sig.Amount, sig.Leg)

	marginEvent := func(kind domain.DealEventKind, cause string) domain.DealEvent {
		return t.event(ctx, p, kind, domain.MarginEvent{Leg: sig.Leg, Amount: sig.Amount, Error: cause})
	}
	exch, err := t.tradingExchangeForLeg(ctx, p, sig.Leg)
	if err == nil {
		err = exch.TransferIsolatedMargin(ctx, p.Symbol, side, sig.Amount.InexactFloat64())
	}
	if err != nil {
		if _, refused := orderguard.AsRefusal(err); refused {
			failed := marginEvent(domain.EventMarginFailed, "not sent: "+err.Error())
			if !t.recordRefusal(ctx, p, what, err, []domain.DealEvent{failed}) {
				t.appendEvents(ctx, failed)
			}
		} else {
			p.ErrorMessage = what + domain.ChangeFailedNote + err.Error()
			t.persistAndPublish(ctx, p, marginEvent(domain.EventMarginFailed, err.Error()))
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	clearGuardNote(p)
	t.persistAndPublish(ctx, p, marginEvent(domain.EventMarginDone, ""))
	return nil
}
