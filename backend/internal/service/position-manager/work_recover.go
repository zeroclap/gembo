package positionmanager

// What a start makes of a work order that was stopped in the middle of a chunk.
// The other startup phases have said what the orders and positions are; here the
// chunk's orders are counted once, unequal legs are cut back, and an interrupted
// entry ends: an entry is never sent again. An interrupted exit goes back to
// waiting, since it only reduces.

import (
	"context"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// recoverWorkOrders settles the orders that a stopped process left sending.
func (t *Trader) recoverWorkOrders(ctx context.Context) error {
	if t.work == nil {
		return nil
	}
	orders, err := t.work.store.ListActiveWorkOrders(ctx)
	if err != nil {
		return fmt.Errorf("list the work orders: %w", err)
	}
	for i := range orders {
		if o := &orders[i]; o.State == domain.WorkSending {
			t.recoverWorkOrder(ctx, o)
		}
	}
	return nil
}

func (t *Trader) recoverWorkOrder(ctx context.Context, o *domain.WorkOrder) {
	logger := t.logger.With("work_order_id", o.ID, "deal_id", o.DealID, "chunk", o.Chunks, "phase", o.Phase)
	p, err := t.store.GetPosition(ctx, o.UserID, o.PositionID)
	if err != nil || p == nil {
		logger.Warn("reconcile: work order without its position, left as it is", "error", err)
		return
	}
	entry := o.Phase == domain.WorkEntry
	long, short, opened, unresolvedOrder, err := t.chunkFills(ctx, o.UserID, p.ID, o.ID, o.Chunks)
	if err != nil {
		logger.Warn("reconcile: work order's orders not read, left as it is", "error", err)
		return
	}
	// What the chunk added to each leg going in, or took from it coming out.
	net := [2]legSum{long, short}
	if entry {
		for i := range net {
			net[i].qty, net[i].value = opened[i].qty.Sub(net[i].qty), opened[i].value
		}
	}
	// The first chunk opened the position, which says what it holds.
	first := entry && o.Progress.EntryChunks == 0
	if first {
		net = [2]legSum{
			{qty: legBaseQty(p, "long"), value: legBaseQty(p, "long").Mul(p.LongEntryPrice)},
			{qty: legBaseQty(p, "short"), value: legBaseQty(p, "short").Mul(p.ShortEntryPrice)},
		}
	}

	note := ""
	if unresolvedOrder {
		note = "an order's result is unknown: check the venue"
	} else if !first && !net[0].qty.Equal(net[1].qty) && holdsContracts(p.Status) {
		note = t.recoverUnequal(ctx, o, p, net[0].qty, net[1].qty)
		long, short, opened, unresolvedOrder, err = t.chunkFills(ctx, o.UserID, p.ID, o.ID, o.Chunks)
		if err != nil {
			logger.Warn("reconcile: work order's orders not read after the cut, left as it is", "error", err)
			return
		}
		net = [2]legSum{long, short}
		if entry {
			for i := range net {
				net[i].qty, net[i].value = opened[i].qty.Sub(net[i].qty), opened[i].value
			}
		}
		if p, err = t.store.GetPosition(ctx, o.UserID, o.PositionID); err != nil || p == nil {
			logger.Warn("reconcile: work order without its position, left as it is", "error", err)
			return
		}
	}
	matched := decimal.Max(decimal.Zero, decimal.Min(net[0].qty, net[1].qty))
	longPrice, shortPrice := net[0].price(), net[1].price()
	if entry && !first {
		longPrice, shortPrice = opened[0].price(), opened[1].price()
	}
	size := matched
	if p.SizeType == domain.SizeTypePrice {
		size = matched.Mul(longPrice.Add(shortPrice)).Div(decimal.NewFromInt(2))
	}
	equalLegs := legBaseQty(p, "long").Equal(legBaseQty(p, "short"))
	held := holdsContracts(p.Status)
	now := t.work.now().UTC()

	row, err := t.changeWork(ctx, o.ID, t.settle(ctx, func(row *domain.WorkOrder) string {
		if row.State != domain.WorkSending || row.Chunks != o.Chunks {
			return ""
		}
		if !entry {
			countExit(row, matched, longPrice, shortPrice)
			if unresolvedOrder {
				endOrder(row, domain.WorkUnknownOrder)
				return domain.WorkUnknownOrder
			}
			row.State = domain.WorkWaiting
			return ""
		}
		countEntry(row, p, row.Progress.EntryRule-1, size, matched, matched, longPrice, shortPrice, now)
		reason := domain.WorkInterrupted
		if unresolvedOrder {
			reason = domain.WorkUnknownOrder
			row.EntryEndReason = reason
			endOrder(row, reason)
			return reason
		}
		endEntry(row, reason, held && equalLegs, now)
		return reason
	}))
	t.settled(ctx, o.ID, row, err)
	logger.Info("reconcile: work order settled", "matched_base_qty", matched, "note", note)
}

// recoverUnequal cuts back the leg that a stopped chunk left larger, and returns
// what to say of it.
func (t *Trader) recoverUnequal(ctx context.Context, o *domain.WorkOrder, p *domain.Position, long, short decimal.Decimal) string {
	ctx = orderguard.WithPath(orderguard.WithPath(ctx, orderguard.PathReconcile), pathOfPhase(o.Phase))
	ctx = withWork(ctx, o, o.Chunks, t.work.now().UTC())
	release := t.holdPosition(p.ID)
	defer release()
	larger := "long"
	if short.GreaterThan(long) {
		larger = "short"
	}
	if o.Phase == domain.WorkExit {
		// The leg that filled less is the one that still holds more.
		if larger == "long" {
			larger = "short"
		} else {
			larger = "long"
		}
	}
	exch, err := t.tradingExchangeForLeg(ctx, p, larger)
	if err != nil {
		return "the legs are unequal and the larger was not cut back: " + err.Error()
	}
	qty := long.Sub(short).Abs()
	// Asked here, so that a refusal is told on the position, which nothing else
	// writes during a start.
	if err := t.guard.AllowReduce(ctx); err != nil {
		contracts := baseQtyToContracts(qty, legContractSize(p, larger))
		t.recordRefusal(ctx, p, "cut of the larger leg", err, nil, orderIntent(p, larger, "close", contracts))
		return "the legs are unequal and the larger was not cut back: " + err.Error()
	}
	record, _, note := t.cutBack(ctx, o, p, &resizeLeg{name: larger, exch: exch}, qty)
	if record == nil {
		return note
	}
	records := []*domain.ExchangeOrder{record}
	var fills []legFill
	if !unresolved(record.Status) && record.FilledQty.IsPositive() {
		fills = []legFill{{leg: larger, order: record, record: record}}
		t.recordRealized(ctx, p, larger, legEntryPrice(p, larger), record)
	}
	if err := t.persistFills(ctx, o.UserID, p, fills, records,
		t.event(ctx, p, domain.EventSizeChanged, domain.SizeEvent{Action: domain.SizeActionReduce, BaseQty: record.FilledBaseQty})); err != nil {
		t.logger.Error("reconcile: write the cut of a work order's leg", "work_order_id", o.ID, "error", err)
	}
	return note
}
