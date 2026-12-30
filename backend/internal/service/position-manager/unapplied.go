package positionmanager

import (
	"context"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// Notes of a size change whose fills a start added to the position.
const (
	interruptedNote = "a size change was interrupted by a restart: the fills the venues have were added to the position"
	unequalNote     = "; the legs are unequal, check them"
)

// rebalanceNote begins every message of a rebalance that did not go through.
const rebalanceNote = "rebalance of the "

// applyFoundFills adds to each open position the fills that no write of it has
// had (issue #362): a size change that the process stopped in the middle of. It
// runs after resolveOrders, which says what became of each order, and before the
// positions are compared with their venues. Without it the venue holds what the
// record does not, and a close, which is sized from the record, leaves it there.
func (t *Trader) applyFoundFills(ctx context.Context) error {
	ctx = orderguard.WithPath(ctx, orderguard.PathReconcile)
	orders, err := t.store.ListUnappliedOrders(ctx)
	if err != nil {
		return fmt.Errorf("list unapplied orders: %w", err)
	}
	type key struct{ user, position string }
	var keys []key
	byPosition := make(map[key][]domain.ExchangeOrder)
	for _, o := range orders {
		k := key{o.UserID, o.PositionID}
		if _, ok := byPosition[k]; !ok {
			keys = append(keys, k)
		}
		byPosition[k] = append(byPosition[k], o)
	}
	for _, k := range keys {
		if err := t.applyToPosition(ctx, k.user, k.position, byPosition[k]); err != nil {
			t.logger.Error("reconcile: apply found fills, left for the next start",
				"position_id", k.position, "error", err)
		}
	}
	return nil
}

// applyToPosition applies the orders of one position. An order whose result is
// still not known is left for a later start.
func (t *Trader) applyToPosition(ctx context.Context, userID, positionID string, orders []domain.ExchangeOrder) error {
	p, err := t.store.GetPosition(ctx, userID, positionID)
	if err != nil {
		return fmt.Errorf("read position: %w", err)
	}

	var ids []string
	var found []domain.ExchangeOrder
	for _, o := range orders {
		if unresolved(o.Status) {
			continue
		}
		ids = append(ids, o.ID)
		if o.FilledQty.IsPositive() {
			found = append(found, o)
		}
	}

	// Only a position that holds contracts has a record to add to: one that is
	// opening is read from the venues (recoverStuckOpening), and one that ended
	// holds nothing.
	if p == nil || !holdsContracts(p.Status) || len(found) == 0 {
		return t.store.ApplyFills(ctx, userID, nil, ids)
	}

	longNet, shortNet := t.addFills(ctx, p, found)
	equal := legBaseQty(p, "long").Equal(legBaseQty(p, "short"))
	p.ErrorMessage = interruptedNote
	if !equal {
		p.ErrorMessage += unequalNote
	}
	if p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen {
		p.Status = heldStatus(p)
	}

	kind, change := domain.EventSizeChanged, sizeMoved(longNet, shortNet)
	if !equal {
		kind, change.Error = domain.EventSizeFailed, interruptedNote+unequalNote
	}
	if err := t.store.ApplyFills(ctx, userID, p, ids, t.event(ctx, p, kind, change)); err != nil {
		return err
	}
	t.logger.Warn("reconcile: added fills of an interrupted size change", "position_id", p.ID,
		"long_base_qty", legBaseQty(p, "long"), "short_base_qty", legBaseQty(p, "short"))
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	return nil
}

// settleOrders adds to an open position the fills of its orders that no write of
// it has had, before anything is sized from its record (issue #368): a reduction
// that a restart or a failed call left out of it would otherwise be made again.
// An order still without a result is asked for, once. It returns false when what
// an order did is not known or could not be written, and then nothing may be
// sent for the position. The caller holds reactMu.
func (t *Trader) settleOrders(ctx context.Context, p *domain.Position) bool {
	logger := t.logger.With("position_id", p.ID)
	orders, err := t.store.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil {
		logger.Error("reactor: list the position's orders", "error", err)
		return false
	}
	var ids []string
	var found []domain.ExchangeOrder
	for i := range orders {
		o := &orders[i]
		if !o.Unapplied {
			continue
		}
		if unresolved(o.Status) {
			t.resolveOrder(ctx, o, askOnce)
		}
		if unresolved(o.Status) {
			note := fmt.Sprintf("%sother leg is held: the result of order %s on %s is unknown: check the venue",
				rebalanceNote, o.ClientOrderID, o.ExchangeID)
			if p.ErrorMessage != note {
				logger.Warn("reactor: an order's result is unknown, nothing is sent", "client_order_id", o.ClientOrderID)
				p.ErrorMessage = note
				t.noteOnPosition(ctx, p)
			}
			return false
		}
		ids = append(ids, o.ID)
		if o.FilledQty.IsPositive() {
			found = append(found, *o)
		}
	}
	if len(ids) == 0 {
		return true
	}

	var changed *domain.Position
	var events []domain.DealEvent
	if len(found) > 0 {
		longNet, shortNet := t.addFills(ctx, p, found)
		clearRebalanceNote(p)
		p.Status = heldStatus(p)
		changed = p
		events = []domain.DealEvent{t.event(ctx, p, domain.EventSizeChanged, sizeMoved(longNet, shortNet))}
	}
	if err := t.store.ApplyFills(ctx, p.UserID, changed, ids, events...); err != nil {
		logger.Error("reactor: add found fills", "error", err)
		return false
	}
	if changed != nil {
		logger.Warn("reactor: added fills that the position did not have",
			"long_base_qty", legBaseQty(p, "long"), "short_base_qty", legBaseQty(p, "short"))
		t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	}
	return true
}

// addFills adds what these orders filled to p, counting what a close realized,
// and returns by how much each leg moved, in base units.
func (t *Trader) addFills(ctx context.Context, p *domain.Position, orders []domain.ExchangeOrder) (
	longNet, shortNet decimal.Decimal) {
	fills := make([]legFill, len(orders))
	for i := range orders {
		o := &orders[i]
		fills[i] = legFill{leg: o.Leg, increase: o.Action == "open", order: o}
	}
	longNet, shortNet = movedBy(p, fills)
	for _, f := range fills {
		if !f.increase {
			t.recordRealized(ctx, p, f.leg, legEntryPrice(p, f.leg), f.order)
		}
		applyFill(p, f)
	}
	followRequested(p, longNet, shortNet)
	return longNet, shortNet
}

// movedBy is by how much these fills move each leg of p, in base units.
func movedBy(p *domain.Position, fills []legFill) (long, short decimal.Decimal) {
	for _, f := range fills {
		base := contractsToBaseQty(f.order.FilledQty, legContractSize(p, f.leg))
		if !f.increase {
			base = base.Neg()
		}
		if f.leg == "long" {
			long = long.Add(base)
		} else {
			short = short.Add(base)
		}
	}
	return long, short
}

// followRequested moves what was asked for with a change that both legs made
// alike: that is the change that was made.
func followRequested(p *domain.Position, longNet, shortNet decimal.Decimal) {
	if !longNet.Equal(shortNet) || longNet.IsZero() {
		return
	}
	p.RequestedBaseQty = decimal.Max(decimal.Zero, p.RequestedBaseQty.Add(longNet))
	if p.SizeType == domain.SizeTypeQuantity {
		p.RequestedSize = decimal.Max(decimal.Zero, p.RequestedSize.Add(longNet))
	}
}

// sizeMoved is the size event of legs that moved by these amounts.
func sizeMoved(longNet, shortNet decimal.Decimal) domain.SizeEvent {
	action := domain.SizeActionIncrease
	if longNet.Add(shortNet).IsNegative() {
		action = domain.SizeActionReduce
	}
	return domain.SizeEvent{Action: action, BaseQty: decimal.Max(longNet.Abs(), shortNet.Abs())}
}

// holdsContracts says whether a position of this status records contracts.
func holdsContracts(s domain.PositionStatus) bool {
	switch s {
	case domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen, domain.PositionStatusClosing:
		return true
	}
	return false
}
