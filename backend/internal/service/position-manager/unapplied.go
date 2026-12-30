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

	// How much each leg moved, in base units.
	var longNet, shortNet decimal.Decimal
	for i := range found {
		o := &found[i]
		increase := o.Action == "open"
		base := contractsToBaseQty(o.FilledQty, legContractSize(p, o.Leg))
		if !increase {
			t.recordRealized(ctx, p, o.Leg, legEntryPrice(p, o.Leg), o)
			base = base.Neg()
		}
		if o.Leg == "long" {
			longNet = longNet.Add(base)
		} else {
			shortNet = shortNet.Add(base)
		}
		applyFill(p, legFill{leg: o.Leg, increase: increase, order: o})
	}

	// A change that both legs made in full is the change that was asked for.
	equal := legBaseQty(p, "long").Equal(legBaseQty(p, "short"))
	if longNet.Equal(shortNet) && !longNet.IsZero() {
		p.RequestedBaseQty = decimal.Max(decimal.Zero, p.RequestedBaseQty.Add(longNet))
		if p.SizeType == domain.SizeTypeQuantity {
			p.RequestedSize = decimal.Max(decimal.Zero, p.RequestedSize.Add(longNet))
		}
	}
	p.ErrorMessage = interruptedNote
	if !equal {
		p.ErrorMessage += unequalNote
	}
	if p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen {
		p.Status = heldStatus(p)
	}

	net := decimal.Max(longNet.Abs(), shortNet.Abs())
	action := domain.SizeActionIncrease
	if longNet.Add(shortNet).IsNegative() {
		action = domain.SizeActionReduce
	}
	kind, cause := domain.EventSizeChanged, ""
	if !equal {
		kind, cause = domain.EventSizeFailed, interruptedNote+unequalNote
	}
	if err := t.store.ApplyFills(ctx, userID, p, ids,
		t.event(ctx, p, kind, domain.SizeEvent{Action: action, BaseQty: net, Error: cause})); err != nil {
		return err
	}
	t.logger.Warn("reconcile: added fills of an interrupted size change", "position_id", p.ID,
		"long_base_qty", legBaseQty(p, "long"), "short_base_qty", legBaseQty(p, "short"))
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	return nil
}

// holdsContracts says whether a position of this status records contracts.
func holdsContracts(s domain.PositionStatus) bool {
	switch s {
	case domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen, domain.PositionStatusClosing:
		return true
	}
	return false
}
