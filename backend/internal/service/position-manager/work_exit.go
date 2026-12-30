package positionmanager

// What the executor does with a work order that exits. A stop-loss, a max hold,
// a rule that closes all at once and the last chunk close the whole position,
// as any close does, and are never split. Any other chunk reduces both legs by
// the same quantity. Everything here only reduces, so neither the kill switch
// nor a cap holds it back.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/internal/pkg/pairbooks"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// exitBooks reads both books once for the rules of one decision, and says why
// there are none.
type exitBooks struct {
	books *pairbooks.Books
	why   string
	read  bool
}

// readExitBooks reads both books of p's pair, once.
func (t *Trader) readExitBooks(ctx context.Context, p *domain.Position, b *exitBooks) {
	if b.read {
		return
	}
	b.read = true
	if t.marketStore == nil {
		b.why = "no_market_data"
		return
	}
	books, issues, err := pairbooks.Source{Markets: t.marketStore, Reader: t.depthReader, Quality: t.quality}.
		Read(ctx, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	switch {
	case err != nil:
		t.logger.Warn("work order: read the books of an exit", "position_id", p.ID, "error", err)
		b.why = "depth_unavailable"
	case books == nil:
		b.why = "depth_unavailable"
		t.logger.Warn("work order: the books cannot be used", "position_id", p.ID, "reason", pairbooks.Describe(issues))
	default:
		b.books = books
	}
}

// exitPrices are the average prices at which qty of each leg would be closed now.
func (b *exitBooks) exitPrices(qty decimal.Decimal) (long, short decimal.Decimal, why string) {
	if b.books == nil {
		return long, short, b.why
	}
	walked, err := b.books.Walk(qty)
	if err != nil || !walked.Long.Out.AvgPrice.Valid || !walked.Short.Out.AvgPrice.Valid {
		return long, short, "depth_exhausted"
	}
	return walked.Long.Out.AvgPrice.Decimal, walked.Short.Out.AvgPrice.Decimal, ""
}

// exitDecision is the record of a decision on an exit, not sent unless the
// caller says so.
func exitDecision(o *domain.WorkOrder, r pairReading, f domain.Figures, long, short decimal.Decimal, base decimal.Decimal,
	booked bool) execlog.Chunk {
	var longOut, shortOut decimal.NullDecimal
	if booked && long.IsPositive() && short.IsPositive() {
		longOut, shortOut = decimal.NewNullDecimal(long), decimal.NewNullDecimal(short)
	}
	return execlog.Chunk{
		BaseQty: base, Conditions: judgeRules(o.Exit.Rules, f),
		Long:  logLeg(r.Long, decimal.NullDecimal{}, longOut, nil),
		Short: logLeg(r.Short, decimal.NullDecimal{}, shortOut, nil),
	}
}

// quantityOf is p with its size stated as a quantity, to size a chunk of what it
// holds.
func quantityOf(p *domain.Position) *domain.Position {
	q := *p
	q.SizeType = domain.SizeTypeQuantity
	return &q
}

// exitChunkBase is the base quantity of the configured chunk of an exit, zero
// for all at once.
func (t *Trader) exitChunkBase(ctx context.Context, p *domain.Position, terms *domain.ExitTerms) (decimal.Decimal, error) {
	if !terms.ChunkSize.IsPositive() || terms.SizeType != domain.SizeTypePrice {
		return terms.ChunkSize, nil
	}
	var sum, n decimal.Decimal
	for _, venue := range []string{p.LongExchangeID, p.ShortExchangeID} {
		if tk := t.limitTicker(ctx, venue, p.Symbol); tk != nil {
			if at := ordersize.PriceOf(tk); at.IsPositive() {
				sum, n = sum.Add(at), n.Add(decimal.NewFromInt(1))
			}
		}
	}
	if n.IsZero() {
		return decimal.Zero, fmt.Errorf("no price for %s, so a chunk in money cannot be converted", p.Symbol)
	}
	limits, err := t.loadOrderLimits(ctx, p, p.LongContractSize, p.ShortContractSize)
	if err != nil {
		return decimal.Zero, fmt.Errorf("load order limits: %w", err)
	}
	base := ordersize.FloorToStep(terms.ChunkSize.Div(sum.Div(n)), limits.step())
	if !base.IsPositive() {
		return decimal.Zero, errors.New("the chunk is less than one step of the venues")
	}
	return base, nil
}

// exitChunk exits by the first of the confirmed rules that still holds at the
// size it would send.
func (t *Trader) exitChunk(ctx context.Context, o *domain.WorkOrder, confirmed []int) {
	if o.Exit == nil || o.PositionID == "" {
		return
	}
	ctx = orderguard.WithPath(ctx, orderguard.PathExitOrder)
	release := sync.OnceFunc(t.holdPosition(o.PositionID))
	defer release()
	p, err := t.openPosition(ctx, o.UserID, o.PositionID)
	if err != nil {
		t.work.wait(o.ID, t.work.bookBackoff)
		return // closing, or closed, which ends or moves the order
	}
	if p.CloseReason == domain.CloseReasonFailed {
		t.holdWork(ctx, o, "close_failed", "a close of the position failed, so it is not sent again by itself: close it",
			t.work.holdBackoff)
		return
	}
	long, short := legBaseQty(p, "long"), legBaseQty(p, "short")
	held := decimal.Min(long, short)
	if !held.IsPositive() {
		held = decimal.Max(long, short)
	}
	chunk, err := t.exitChunkBase(ctx, p, o.Exit)
	if err != nil {
		t.holdWork(ctx, o, "order_limits", err.Error(), t.work.holdBackoff)
		return
	}

	reading := t.readPair(ctx, o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	var books exitBooks
	var last execlog.Chunk
	for _, i := range confirmed {
		if i >= len(o.Exit.Rules) {
			continue
		}
		rule := o.Exit.Rules[i]
		base, full := held, rule.AllAtOnce || !chunk.IsPositive()
		if !full {
			_, sized, problem := t.chunkSize(ctx, quantityOf(p), held, chunk)
			switch {
			case errors.Is(problem, errRemainderSmall):
				full = true
			case problem != nil:
				t.holdWork(ctx, o, "order_limits", problem.Error(), t.work.holdBackoff)
				return
			case !sized.LessThan(held):
				full = true
			default:
				base = sized
			}
		}
		qty := base
		if full {
			qty = decimal.Max(long, short)
		}

		longPrice, shortPrice, why := reading.Prices(domain.WorkExit)
		booked := comparesSpread(rule)
		if booked {
			if !books.read && !t.work.bookDue(o.LongExchangeID, o.ShortExchangeID) {
				t.work.wait(o.ID, t.work.bookBackoff)
				return
			}
			t.readExitBooks(ctx, p, &books)
			longPrice, shortPrice, why = books.exitPrices(qty)
		}
		figures := reading.Figures(domain.WorkExit, longPrice, shortPrice, why)
		last = exitDecision(o, reading, figures, longPrice, shortPrice, base, booked)
		if !rule.Met(figures) {
			continue
		}

		if full {
			release()
			t.exitAllBy(ctx, o, domain.CloseReasonExitRule, triggerRule, i, ruleTrigger(rule, figures), &last)
			return
		}
		t.sendExitChunk(ctx, o, p, i, base, last)
		return
	}
	t.skipChunk(o, "not_met_at_size", last)
	t.work.wait(o.ID, t.work.bookBackoff)
}

// ruleTrigger is what a rule saw when it fired, as a close records it: the value
// of its first condition and its limit.
func ruleTrigger(rule domain.Rule, f domain.Figures) domain.ExitTrigger {
	c := rule.Conditions[0]
	value, _, _ := c.Judge(f)
	return domain.ExitTrigger{Rule: domain.TriggerExitRule, Observed: value.Decimal, Threshold: c.Limit}
}

// sendExitChunk reduces both legs by base.
func (t *Trader) sendExitChunk(ctx context.Context, o *domain.WorkOrder, p *domain.Position, rule int, base decimal.Decimal,
	decided execlog.Chunk) {
	if !t.feedReady(ctx, p, orderguard.PathExitOrder) {
		t.holdWork(ctx, o, "feed_stale", feedStaleDetail, t.work.holdBackoff)
		return
	}
	legs, err := t.chunkLegs(ctx, p, "close", base)
	if err != nil {
		t.holdWork(ctx, o, "credential", err.Error(), t.work.holdBackoff)
		return
	}
	if err := t.guard.AllowReduce(ctx); err != nil {
		t.refuseExit(ctx, o, decided, err, []domain.ExchangeOrder{legs[0].record, legs[1].record})
		return
	}
	now := t.work.now().UTC()
	if !t.claimChunk(ctx, o, domain.WorkExit, rule, triggerRule, base) {
		return
	}
	t.releaseHold(o)
	decided.Send = true
	t.logChunk(o, o.Chunks, decided)

	ctx = withExit(withWork(ctx, o, o.Chunks, now), decided)
	t.logger.Info("work order exiting a chunk", "work_order_id", o.ID, "position_id", p.ID, "symbol", p.Symbol,
		"chunk", o.Chunks, "base_qty", base)
	if !t.sendChunk(ctx, ctx, p, legs, base, false) {
		t.failChunk(ctx, o, domain.WorkExit)
		return
	}
	t.settleChunk(ctx, o, p, legs, chunkOutcome{phase: domain.WorkExit, rule: rule, trigger: triggerRule})
}

// failChunk puts back to waiting a claimed chunk of which nothing was sent.
func (t *Trader) failChunk(ctx context.Context, o *domain.WorkOrder, phase domain.WorkPhase) {
	_, err := t.changeWork(ctx, o.ID, func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
		if row.State != domain.WorkSending || row.Phase != phase {
			return nil, store.ErrNoChange
		}
		row.State = domain.WorkWaiting
		return nil, nil
	})
	if err != nil {
		t.logger.Error("work order: put back a chunk that was not sent", "work_order_id", o.ID, "error", err)
	}
	t.work.wait(o.ID, t.work.holdBackoff)
}

// refuseExit holds an exit that the order guard refused: nothing is sent and the
// position stays as it is.
func (t *Trader) refuseExit(ctx context.Context, o *domain.WorkOrder, decided execlog.Chunk, refusal error,
	wouldSend []domain.ExchangeOrder) {
	reason := "order_guard"
	if r, ok := orderguard.AsRefusal(refusal); ok {
		reason += "/" + string(r.Rule)
	}
	if orderguard.IsDryRun(refusal) && t.work.heldBy(o.ID) != reason {
		t.recordDryRun(ctx, wouldSend)
	}
	decided.Reason = reason
	t.skipChunk(o, reason, decided)
	t.holdWork(ctx, o, reason, refusal.Error(), t.work.holdBackoff)
}

// exitAll closes the whole position for a stop-loss or a max hold.
func (t *Trader) exitAll(ctx context.Context, o *domain.WorkOrder, reason domain.CloseReason, trigger string, rule int) {
	if o.Exit == nil || o.PositionID == "" {
		return
	}
	var seen domain.ExitTrigger
	switch reason {
	case domain.CloseReasonExitStopLoss:
		long, short, why := t.readPair(ctx, o.Symbol, o.LongExchangeID, o.ShortExchangeID).Prices(domain.WorkExit)
		spread := domain.ExitSpreadOf(long, short)
		// It was asked for on a quote; it goes on the quote there is now.
		if why != "" || !spread.Valid || spread.Decimal.LessThan(o.Exit.StopLossSpreadPct) {
			return
		}
		seen = domain.ExitTrigger{Rule: domain.TriggerStopLoss, Observed: spread.Decimal, Threshold: o.Exit.StopLossSpreadPct}
	case domain.CloseReasonExitMaxHold:
		limit := time.Duration(o.Exit.MaxHoldMs) * time.Millisecond
		var held time.Duration
		if at := o.Progress.FirstFillAt; at != nil {
			held = t.work.now().Sub(*at)
		}
		seen = domain.ExitTrigger{Rule: domain.TriggerTimeout,
			Observed: decimal.NewFromInt(int64(held / time.Second)), Threshold: decimal.NewFromInt(int64(limit / time.Second))}
	}
	ctx = orderguard.WithPath(ctx, orderguard.PathExitOrder)
	t.exitAllBy(ctx, o, reason, trigger, rule, seen, nil)
}

// exitAllBy marks the position closing and closes it, as any close does, then
// counts on the order what it closed. decided is the decision to record, nil
// when no rule was judged.
func (t *Trader) exitAllBy(ctx context.Context, o *domain.WorkOrder, reason domain.CloseReason, trigger string, rule int,
	seen domain.ExitTrigger, decided *execlog.Chunk) {
	p := t.markExiting(ctx, o, reason, seen, decided)
	if p == nil {
		return
	}
	heldLong, heldShort := legBaseQty(p, "long"), legBaseQty(p, "short")
	base := decimal.Max(heldLong, heldShort)

	// The claim is for the record: a close is never held back for it.
	now := t.work.now().UTC()
	claimed := t.claimChunk(ctx, o, domain.WorkExit, rule, trigger, base)
	if !claimed {
		if row, err := t.work.store.GetWorkOrder(ctx, o.UserID, o.ID); err == nil && row != nil {
			*o = *row
		}
	}
	if decided == nil {
		decided = &execlog.Chunk{BaseQty: base}
	}
	decided.BaseQty, decided.Send = base, true
	t.releaseHold(o)
	t.logChunk(o, o.Chunks, *decided)

	chunk := o.Chunks
	ctx = withExit(withWork(ctx, o, chunk, now), *decided)
	if err := t.executeClose(ctx, o.UserID, p.ID); err != nil {
		t.logUnfinished(ctx, "exit of a work order failed", p.ID, err)
	}
	t.settleClose(ctx, o, p.ID, chunk)
}

// markExiting marks the position of an exit order closing, when it can be closed
// by itself, and returns it as it was.
func (t *Trader) markExiting(ctx context.Context, o *domain.WorkOrder, reason domain.CloseReason, seen domain.ExitTrigger,
	decided *execlog.Chunk) *domain.Position {
	// The reactor and size changes write positions too: wait out the event the
	// reactor is handling and write to the position as it is now.
	t.reactMu.Lock()
	defer t.reactMu.Unlock()
	if _, held := t.held.Load(o.PositionID); held {
		return nil
	}
	p, err := t.store.GetPosition(ctx, o.UserID, o.PositionID)
	if err != nil {
		t.logger.Error("work order: get the position to close", "position_id", o.PositionID, "error", err)
		return nil
	}
	if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) {
		return nil
	}
	if p.CloseReason == domain.CloseReasonFailed {
		t.holdWork(ctx, o, "close_failed", "a close of the position failed, so it is not sent again by itself: close it",
			t.work.holdBackoff)
		return nil
	}
	if !t.feedReady(ctx, p, orderguard.PathExitOrder) {
		t.holdWork(ctx, o, "feed_stale", feedStaleDetail, t.work.holdBackoff)
		return nil
	}
	// Asked before the position is marked closing, so that a refusal leaves it
	// open rather than bouncing it.
	if err := t.guard.AllowReduce(ctx); err != nil {
		var d execlog.Chunk
		if decided != nil {
			d = *decided
		}
		t.refuseExit(ctx, o, d, err, closeIntents(p))
		return nil
	}

	was := *p
	p.Status, p.CloseReason = domain.PositionStatusClosing, reason
	snapshot := domain.ExitSnapshot{TakenAt: t.work.now().UTC(), Source: domain.ExitInHand, Trigger: &seen}
	requested := t.event(ctx, p, domain.EventCloseRequested, domain.CloseRequestedEvent{Reason: reason, Exit: &snapshot})
	if err := t.store.UpdatePosition(ctx, p, requested); err != nil {
		t.logger.Error("work order: update position to closing", "position_id", p.ID, "error", err)
		return nil
	}
	if t.redis != nil {
		t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	}
	t.logger.Info("work order: closing the position", "work_order_id", o.ID, "position_id", p.ID,
		"close_reason", reason)
	return &was
}

// legSum is what the orders of one leg filled.
type legSum struct{ qty, value decimal.Decimal }

func (s legSum) price() decimal.Decimal {
	if !s.qty.IsPositive() {
		return decimal.Zero
	}
	return s.value.Div(s.qty)
}

// chunkFills is what each leg's orders of one chunk of an order added to and
// took from the position: opened less closed going in, closed going out.
func (t *Trader) chunkFills(ctx context.Context, userID, positionID, orderID string, chunk int) (
	long, short legSum, opened [2]legSum, unresolvedOrder bool, err error) {
	orders, err := t.store.ListOrdersByPosition(ctx, userID, positionID)
	if err != nil {
		return long, short, opened, false, fmt.Errorf("list the position's orders: %w", err)
	}
	for _, o := range orders {
		if o.WorkOrderID != orderID || o.WorkChunk != chunk {
			continue
		}
		if unresolved(o.Status) {
			unresolvedOrder = true
			continue
		}
		sum := legSum{qty: o.FilledBaseQty, value: o.FilledBaseQty.Mul(o.AveragePrice)}
		leg, i := &long, 0
		if o.Leg == "short" {
			leg, i = &short, 1
		}
		if o.Action == "open" {
			opened[i].qty, opened[i].value = opened[i].qty.Add(sum.qty), opened[i].value.Add(sum.value)
		} else {
			leg.qty, leg.value = leg.qty.Add(sum.qty), leg.value.Add(sum.value)
		}
	}
	return long, short, opened, unresolvedOrder, nil
}

// countExit adds what a chunk closed to the progress of a row.
func countExit(row *domain.WorkOrder, matched, longPrice, shortPrice decimal.Decimal) {
	if !matched.IsPositive() {
		return
	}
	pr := &row.Progress
	pr.ExitBaseQty = pr.ExitBaseQty.Add(matched)
	pr.ExitLongValue = pr.ExitLongValue.Add(longPrice.Mul(matched))
	pr.ExitShortValue = pr.ExitShortValue.Add(shortPrice.Mul(matched))
	pr.ExitChunks++
}

// settleClose counts on an order what the close of its whole position closed.
func (t *Trader) settleClose(ctx context.Context, o *domain.WorkOrder, positionID string, chunk int) {
	ctx = context.WithoutCancel(ctx)
	long, short, _, _, err := t.chunkFills(ctx, o.UserID, positionID, o.ID, chunk)
	if err != nil {
		t.logger.Error("work order: read what a close filled", "work_order_id", o.ID, "error", err)
		return
	}
	matched := decimal.Min(long.qty, short.qty)
	row, err := t.changeWork(ctx, o.ID, func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
		countExit(row, matched, long.price(), short.price())
		if row.State == domain.WorkSending {
			// The close did not complete: the position is held again.
			row.State = domain.WorkWaiting
		}
		return nil, nil
	})
	switch {
	case err != nil:
		t.logger.Error("work order: record a close", "work_order_id", o.ID, "error", err)
	case row != nil && row.State == domain.WorkEnded:
		t.logEnd(ctx, row)
	}
}

// exitSummary is what an exit by rules had filled when its own close, of these
// legs, ends the position, and nil for a close that is no work order's.
func (t *Trader) exitSummary(ctx context.Context, long, short *closeLeg) *domain.WorkSummary {
	tag, ok := workOf(ctx)
	if !ok || tag.exit == nil {
		return nil
	}
	row := tag.order
	countExit(&row, decimal.Min(long.record.FilledBaseQty, short.record.FilledBaseQty),
		long.record.AveragePrice, short.record.AveragePrice)
	s := domain.SummarizeWork(&row, domain.WorkExit)
	// The orders are filled: this read holds none of them back.
	s.FundingAPRPct = t.fundingAPRNow(ctx, &row)
	return s
}
