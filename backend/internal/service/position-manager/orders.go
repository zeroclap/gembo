package positionmanager

// Sending an order, and finding out what became of one whose call failed (issue
// #67).
//
// An order is known to the venue by the ID the venue gives it, which Gembo learns
// only from the reply. If the call fails after the venue accepted the order (a
// timeout, a dropped connection, a reply that does not parse), the order may
// exist while Gembo has no ID for it. So every order is stored, with a client
// order ID derived from its position, leg, action and step
// (internal/pkg/clientorder), before it is sent, and sent with that ID. What
// happens to a call that fails:
//
//   - The venue answered with a refusal (base.ErrOrderRejected), a reduce-only
//     order had nothing to reduce (base.ErrPositionAlreadyClosed), or the order
//     guard held the call back: no order exists. The record is "failed".
//   - Anything else leaves it open. The record becomes "unknown" and the venue
//     is asked for the order by its client order ID, several times, because a
//     venue can lag behind its own accepted order.
//     - Found: it is the order, whatever the call said.
//     - The venue answers that it has none: for an order that opens or adds, the
//     record is "failed". Sending it again would be a new decision, which needs
//     the order guard's approval, and the guard has used it. A reduce-only
//     order is sent once more, with the same ID: if the first call did reach
//     the venue after all, the venue refuses the duplicate and the lookup
//     finds the order, so there is one order and never two.
//     - The venue cannot be asked: the result stays unknown and the error wraps
//     base.ErrOrderUnknown. A caller does not roll back, retry or fail
//     anything on that, because the order may exist. The next start asks
//     again (resolveOrders).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// The states of an order's record that sending adds to the venue's own.
const (
	orderPending = "pending"
	orderUnknown = "unknown"
	orderFailed  = "failed"
)

// askOnce is one lookup, at once: for an order that is asked for again on every
// event of its position.
var askOnce = []time.Duration{0}

// lookupDelays are the waits before each lookup of an order whose call failed,
// and so the number of tries: about fifteen seconds in all. The first is at
// once, since a dropped connection usually leaves the order accepted. A variable
// so that a test does not wait.
var lookupDelays = []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// unresolved says whether a record's status leaves open what became of the
// order: it was stored, or sent, or last seen resting at the venue.
func unresolved(status string) bool {
	switch status {
	case orderPending, "submitted", orderUnknown, "open":
		return true
	}
	return false
}

// isUnknown reports whether err says that an order's result is unknown.
func isUnknown(err error) bool { return errors.Is(err, base.ErrOrderUnknown) }

// storeOrder writes the record of an order before it is sent, with the client
// order ID that it will be sent with. The step is the next one of the position's
// leg and action. The database refuses a second record with an ID, so two
// senders that pick the same step cannot both send it.
func (t *Trader) storeOrder(ctx context.Context, rec *domain.ExchangeOrder) error {
	existing, err := t.store.ListOrdersByPosition(ctx, rec.UserID, rec.PositionID)
	if err != nil {
		return fmt.Errorf("list the position's orders: %w", err)
	}
	step := 1
	for _, o := range existing {
		if o.Leg == rec.Leg && o.Action == rec.Action && o.Step >= step {
			step = o.Step + 1
		}
	}
	rec.Step = step
	rec.ClientOrderID = clientorder.ID(rec.PositionID, rec.Leg, rec.Action, step)
	if tag, ok := workOf(ctx); ok {
		rec.WorkOrderID, rec.WorkChunk = tag.order.ID, tag.chunk
	}
	return t.store.CreateOrder(ctx, rec)
}

// markOrder sets the status of an order's record. It is written even when the
// context has been cancelled: what the record says is what the next start looks
// at.
func (t *Trader) markOrder(ctx context.Context, rec *domain.ExchangeOrder, status string) {
	rec.Status = status
	if err := t.store.UpdateOrder(context.WithoutCancel(ctx), rec); err != nil {
		t.logger.Error("update order record", "order_id", rec.ID, "client_order_id", rec.ClientOrderID,
			"status", status, "error", err)
	}
}

// refused reports whether a call's error says that no order exists: the venue
// said no, there was nothing to reduce, or the order guard held the call back
// before it was sent.
func refused(err error) bool {
	if _, byGuard := orderguard.AsRefusal(err); byGuard {
		return true
	}
	return errors.Is(err, base.ErrOrderRejected) || errors.Is(err, base.ErrPositionAlreadyClosed)
}

// callVenue makes the call that sends rec.
func callVenue(ctx context.Context, exch base.PrivateExchange, rec *domain.ExchangeOrder, symbol string, side domain.OrderSide, amount float64, reduceOnly bool) (*domain.ExchangeOrder, error) {
	var (
		order *domain.ExchangeOrder
		err   error
	)
	if reduceOnly {
		order, err = exch.CloseMarketOrder(ctx, symbol, side, amount, rec.ClientOrderID)
	} else {
		order, err = exch.CreateMarketOrder(ctx, symbol, side, amount, rec.ClientOrderID)
	}
	if err == nil && (order == nil || order.ExchangeOrderID == "") {
		// The venue may have accepted it; the reply does not say which order.
		err = errors.New("the reply names no order")
	}
	return order, err
}

// sendOrder sends the order that rec records, which storeOrder has written, and
// returns the order as the venue has it. It never leaves the answer to "does the
// venue have it" to the caller: the error either says that no order exists, or
// wraps base.ErrOrderUnknown. See the top of this file.
func (t *Trader) sendOrder(
	ctx context.Context,
	exch base.PrivateExchange,
	rec *domain.ExchangeOrder,
	symbol string,
	side domain.OrderSide,
	amount float64,
	reduceOnly bool,
) (*domain.ExchangeOrder, error) {
	if rec.ClientOrderID == "" {
		// Nothing is sent that cannot be asked for afterwards.
		t.markOrder(ctx, rec, orderFailed)
		return nil, fmt.Errorf("%w: the order has no client order ID", base.ErrOrderRejected)
	}
	logger := t.logger.With("exchange", exch.ID(), "symbol", symbol, "side", side,
		"client_order_id", rec.ClientOrderID, "position_id", rec.PositionID)

	order, err := callVenue(ctx, exch, rec, symbol, side, amount, reduceOnly)
	if err == nil {
		return order, nil
	}
	if refused(err) {
		t.markOrder(ctx, rec, orderFailed)
		return nil, err
	}

	// The venue may have the order.
	logger.Warn("order call failed: looking for the order by its client order ID", "error", err)
	t.markOrder(ctx, rec, orderUnknown)
	found, lookupErr := t.lookUpOrder(ctx, exch, rec, symbol, lookupDelays)
	switch {
	case found != nil:
		logger.Warn("the venue has the order, though the call failed", "exchange_order_id", found.ExchangeOrderID)
		return found, nil

	case errors.Is(lookupErr, base.ErrOrderNotFound):
		if !reduceOnly {
			t.markOrder(ctx, rec, orderFailed)
			return nil, fmt.Errorf("the venue has no order with client order ID %s: %w", rec.ClientOrderID, err)
		}
		logger.Warn("the venue has no such order: sending the close again with the same client order ID")
		order, resendErr := callVenue(ctx, exch, rec, symbol, side, amount, reduceOnly)
		if resendErr == nil {
			return order, nil
		}
		// Whatever the venue said, the first call may have got through after all:
		// a duplicate is refused as one, and some venues check the position first.
		if found, _ := t.lookUpOrder(ctx, exch, rec, symbol, lookupDelays); found != nil {
			logger.Warn("the venue has the order", "exchange_order_id", found.ExchangeOrderID)
			return found, nil
		}
		if refused(resendErr) {
			t.markOrder(ctx, rec, orderFailed)
			return nil, resendErr
		}
		return nil, fmt.Errorf("%w: client order ID %s: first call: %v; second call: %v", base.ErrOrderUnknown, rec.ClientOrderID, err, resendErr)

	default:
		return nil, fmt.Errorf("%w: client order ID %s: call: %v; lookup: %v", base.ErrOrderUnknown, rec.ClientOrderID, err, lookupErr)
	}
}

// lookUpOrder asks the venue for the order that rec records, by its client order
// ID, once after each of waits. It returns the order, or an error that wraps
// base.ErrOrderNotFound only if the last answer was that the venue has none.
func (t *Trader) lookUpOrder(ctx context.Context, exch base.PrivateExchange, rec *domain.ExchangeOrder, symbol string,
	waits []time.Duration) (*domain.ExchangeOrder, error) {
	var last error
	for _, wait := range waits {
		if wait > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		order, err := exch.FetchOrderByClientID(ctx, rec.ClientOrderID, symbol)
		if err == nil && order != nil && order.ExchangeOrderID != "" {
			return order, nil
		}
		if err == nil {
			err = errors.New("the reply names no order")
		}
		last = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, last
}

// sendRecorded stores and sends an order that has no polling of its own, and
// writes what the venue answered on its record. rec is what orderIntent made.
func (t *Trader) sendRecorded(ctx context.Context, exch base.PrivateExchange, rec *domain.ExchangeOrder, reduceOnly bool) (*domain.ExchangeOrder, error) {
	if err := t.storeOrder(ctx, rec); err != nil {
		return nil, fmt.Errorf("store the order record: %w", err)
	}
	order, err := t.sendOrder(ctx, exch, rec, rec.Symbol, rec.Side, rec.RequestedQty.InexactFloat64(), reduceOnly)
	if err != nil {
		return nil, err
	}
	adoptOrder(rec, order)
	// A reply that does not say how the order ended, as some venues' do, leaves
	// the record open, so that the venue is asked again if nothing else writes
	// what the order filled (issue #368).
	if rec.Status == "" || (rec.Status == "closed" && !rec.FilledQty.IsPositive()) {
		rec.Status = "submitted"
	}
	if err := t.store.UpdateOrder(ctx, rec); err != nil {
		t.logger.Warn("update order record", "order_id", rec.ID, "error", err)
	}
	return order, nil
}

// adoptOrder copies what the venue says about an order onto its record. The
// record keeps its own quantity and contract size: the venue's are in contracts
// too, but a record that was stored before the order was sent has none yet.
func adoptOrder(rec, venue *domain.ExchangeOrder) {
	rec.ExchangeOrderID = venue.ExchangeOrderID
	rec.Status = venue.Status
	rec.FilledQty = venue.FilledQty
	rec.FilledBaseQty = contractsToBaseQty(venue.FilledQty, rec.ContractSize)
	rec.AveragePrice = venue.AveragePrice
	rec.Cost = venue.Cost
	rec.FeeCost = venue.FeeCost
	rec.RawResponse = venue.RawResponse
	if rec.RequestedQty.IsZero() {
		rec.RequestedQty = venue.RequestedQty
	}
}

// holdUnknown leaves a position as it is because an order's result is not
// known: nothing is rolled back, retried or failed on it, and the position says
// why. Its status stays "opening" or "closing", which the next start looks at.
// events say which orders it is (unknownOrders).
func (t *Trader) holdUnknown(ctx context.Context, p *domain.Position, what string, cause error, events ...domain.DealEvent) error {
	p.ErrorMessage = fmt.Sprintf("%s: an order's result is unknown, so nothing was rolled back or sent again. "+
		"Check the venue; the next start asks for the order by its client order ID: %v", what, cause)
	t.logger.Error("order result unknown: position left as it is", "position_id", p.ID, "status", p.Status, "error", cause)
	t.persistAndPublish(ctx, p, events...)
	return cause
}

// resolveOrders is the first step of startup reconciliation: every order whose
// result was left open, by a call that failed or a process that stopped, is
// asked for at its venue by client order ID, and its record says what the venue
// answered. The position phases that follow then read records that are true.
func (t *Trader) resolveOrders(ctx context.Context) error {
	orders, err := t.store.ListUnresolvedOrders(ctx)
	if err != nil {
		return fmt.Errorf("list unresolved orders: %w", err)
	}
	if len(orders) == 0 {
		return nil
	}
	t.logger.Info("reconcile: resolving orders whose result was left open", "count", len(orders))
	for i := range orders {
		t.resolveOrder(ctx, &orders[i], lookupDelays)
	}
	return nil
}

// resolveOrder asks the venue what became of the order rec records, after each
// of waits, and writes the answer on rec and its row. rec is left as it was
// when the venue cannot be asked.
func (t *Trader) resolveOrder(ctx context.Context, rec *domain.ExchangeOrder, waits []time.Duration) {
	logger := t.logger.With("order_id", rec.ID, "position_id", rec.PositionID, "exchange", rec.ExchangeID,
		"leg", rec.Leg, "action", rec.Action, "client_order_id", rec.ClientOrderID, "was", rec.Status)
	p, err := t.store.GetPosition(ctx, rec.UserID, rec.PositionID)
	if err != nil || p == nil {
		logger.Warn("reconcile: position of an unresolved order not found", "error", err)
		return
	}
	exch, err := t.tradingExchangeForLeg(ctx, p, rec.Leg)
	if err != nil {
		logger.Warn("reconcile: no exchange for an unresolved order", "error", err)
		return
	}
	found, err := t.lookUpOrder(ctx, exch, rec, rec.Symbol, waits)
	switch {
	case found != nil:
		if rec.ContractSize.IsZero() {
			rec.ContractSize = legContractSize(p, rec.Leg)
		}
		adoptOrder(rec, found)
		logger.Info("reconcile: the venue has the order", "status", rec.Status, "filled_qty", rec.FilledQty)
		if uerr := t.store.UpdateOrder(ctx, rec); uerr != nil {
			logger.Error("reconcile: update order record", "error", uerr)
		}
		// One that still rests is not resolved, and may be asked for again.
		if !unresolved(rec.Status) {
			t.recordResolved(ctx, p, rec.ClientOrderID, rec.Status)
		}
	case errors.Is(err, base.ErrOrderNotFound):
		logger.Warn("reconcile: the venue has no such order: it never reached it")
		t.markOrder(ctx, rec, orderFailed)
		t.recordResolved(ctx, p, rec.ClientOrderID, domain.OrderOutcomeNotFound)
	default:
		logger.Warn("reconcile: could not ask for the order, left as it is", "error", err)
	}
}

// recordResolved notes on the deal what the venue said of an order whose result
// was left open.
func (t *Trader) recordResolved(ctx context.Context, p *domain.Position, clientOrderID, outcome string) {
	actor := domain.Actor{Kind: domain.ActorReconcile, Path: string(orderguard.PathReconcile)}
	t.appendEvents(ctx, dealevent.New(p, domain.EventOrderResolved, actor,
		domain.OrderEvent{ClientOrderID: clientOrderID, Outcome: outcome}))
}
