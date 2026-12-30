package positionmanager

// What the executor does with a work order that is entering. The first chunk
// claims the armed deal and opens its position, as an armed deal is entered
// (armed.go); every later one adds to the position. Only the executor calls
// these, so that no two approvals of an open are asked at once.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
)

// runWork carries out what the evaluator found an order due for. It reads the
// order again and asks everything again.
func (t *Trader) runWork(ctx context.Context, s workSignal) {
	defer t.work.done(s.orderID)
	o, err := t.work.store.GetWorkOrder(ctx, s.userID, s.orderID)
	if err != nil {
		t.logger.Warn("work order: read it", "work_order_id", s.orderID, "error", err)
		t.work.wait(s.orderID, t.work.holdBackoff)
		return
	}
	if o == nil || o.State != domain.WorkWaiting {
		return
	}
	switch {
	case s.action == workStopLoss:
		t.exitAll(ctx, o, domain.CloseReasonExitStopLoss, triggerStopLoss, 0)
	case s.action == workMaxHold:
		t.exitAll(ctx, o, domain.CloseReasonExitMaxHold, triggerMaxHold, 0)
	case o.Phase == domain.WorkExit:
		t.exitChunk(ctx, o, s.rules)
	case o.PositionID == "":
		t.firstChunk(ctx, o, s.rules)
	default:
		t.entryChunk(ctx, o, s.rules)
	}
}

// expireEntry ends the entry of an order whose time ran out. One that entered
// nothing expires with its deal, as an armed one does; one that did goes on to
// the exit rules it has.
func (t *Trader) expireEntry(ctx context.Context, o *domain.WorkOrder) {
	if o.PositionID != "" {
		p, err := t.store.GetPosition(ctx, o.UserID, o.PositionID)
		if err != nil || p == nil {
			return
		}
		t.finishEntry(ctx, o, domain.WorkExpired, holdsContracts(p.Status))
		return
	}
	if t.armed == nil {
		return
	}
	expired := workEvent(o, domain.EventExpired, t.workActor(ctx, domain.WorkEntry),
		domain.ExpiredEvent{ExpiresAt: o.Entry.ExpiresAt})
	expired.At = t.work.now().UTC()
	done, err := t.armed.store.ExpireDeal(ctx, o.UserID, o.DealID, expired)
	switch {
	case err != nil:
		t.logger.Warn("work order: expire its deal", "work_order_id", o.ID, "error", err)
	case done:
		t.logger.Info("work order expired", "work_order_id", o.ID, "deal_id", o.DealID)
		if row, err := t.work.store.GetWorkOrder(ctx, o.UserID, o.ID); err == nil && row != nil {
			t.logEnd(ctx, row)
		}
	}
}

// firstPosition is the position that entering an order makes, at its whole size:
// its first chunk sets the size it asks for.
func firstPosition(o *domain.WorkOrder, req domain.DealRequest) *domain.Position {
	return &domain.Position{
		UserID: o.UserID, DealID: o.DealID, Symbol: req.Symbol, Status: domain.PositionStatusPending,
		SizeType: req.SizeType, RequestedSize: req.RequestedSize, ArbitrageType: o.Strategy,
		MaxImpactPct: o.Entry.MaxImpactPct, Leverage: req.Leverage, MarginCapital: req.MarginCapital,
		LongExchangeID: req.LongExchangeID, LongCredentialID: req.LongCredentialID,
		ShortExchangeID: req.ShortExchangeID, ShortCredentialID: req.ShortCredentialID,
	}
}

// firstChunk claims the deal of an order with its position, and opens it.
func (t *Trader) firstChunk(ctx context.Context, o *domain.WorkOrder, confirmed []int) {
	if o.Entry == nil || t.armed == nil {
		return
	}
	if !t.work.now().Before(o.Entry.ExpiresAt) {
		t.expireEntry(ctx, o)
		return
	}
	req, err := requestOf(o)
	if err != nil {
		t.logger.Error("work order: cannot be entered", "work_order_id", o.ID, "error", err)
		t.work.wait(o.ID, t.work.holdBackoff)
		return
	}
	ctx = orderguard.WithPath(ctx, orderguard.PathArmedEntry)
	p := firstPosition(o, req)
	d := &domain.Deal{
		ID: o.DealID, UserID: o.UserID, Strategy: o.Strategy, Request: o.Request,
		OpportunityKey: domain.OpportunityKey(o.Strategy, o.Symbol, o.LongExchangeID, o.ShortExchangeID),
	}
	if !t.armedFeedReady(ctx, d, p) {
		t.holdWork(ctx, o, "feed_stale", feedStaleDetail, t.work.holdBackoff)
		return
	}
	for _, leg := range []string{"long", "short"} {
		if _, err := t.tradingExchangeForLeg(ctx, p, leg); err != nil {
			t.holdWork(ctx, o, "credential", fmt.Sprintf("the %s leg cannot be traded: %v", leg, err), t.work.holdBackoff)
			return
		}
	}
	size, _, problem := t.chunkSize(ctx, p, req.RequestedSize, o.Entry.ChunkSize)
	if problem != nil {
		t.holdWork(ctx, o, "order_limits", problem.Error(), t.work.holdBackoff)
		return
	}
	p.RequestedSize = size
	if !t.work.bookDue(o.LongExchangeID, o.ShortExchangeID) {
		t.work.wait(o.ID, t.work.bookBackoff)
		return
	}
	reading := t.readPair(ctx, o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	signature, _, plan, books, why := t.whyNotEnter(ctx, p)
	if why != nil {
		t.skipEntry(ctx, o, reading, signature, why.Error())
		return
	}
	if books == nil {
		t.skipEntry(ctx, o, reading, "depth", "the order has no max impact")
		return
	}
	figures := reading.Figures(domain.WorkEntry, books.longPredicted, books.shortPredicted, "")
	rule := firstHeld(o.Entry.Rules, confirmed, figures)
	decided := entryDecision(o, reading, figures, books, plan[0])
	if rule < 0 {
		t.skipChunk(o, "not_met_at_size", decided)
		t.work.wait(o.ID, t.work.bookBackoff)
		return
	}

	now := t.work.now().UTC()
	offer, err := t.offerOf(ctx, p)
	if err != nil {
		t.logger.Warn("work order: read the offer", "work_order_id", o.ID, "error", err)
	}
	d.OfferAtCreate = domain.Offer{Schema: domain.OfferSchemaV1, Key: d.OpportunityKey, Absent: domain.OfferGone, ReadAt: now}
	event := domain.TriggeredEvent{}
	if offer != nil {
		d.OfferAtCreate = domain.Offer{
			Schema: domain.OfferSchemaV1, Key: d.OpportunityKey, Version: offer.Version, Arbitrage: offer, ReadAt: now,
		}
		event.OfferVersion, event.EntryTopUSD = offer.Version, offer.EntryTopUSD()
	}
	triggered := dealevent.OfDeal(d, domain.EventTriggered, actorFrom(ctx), event)
	triggered.At = now
	claimed, err := t.work.store.EnterWorkOrder(ctx, d, p, o.ID, triggered)
	switch {
	case err != nil:
		t.logger.Warn("work order: claim its first chunk", "work_order_id", o.ID, "error", err)
		t.work.wait(o.ID, t.work.holdBackoff)
		return
	case !claimed:
		t.logger.Info("work order: no longer waiting to enter", "work_order_id", o.ID)
		return
	}
	o.State, o.Chunks, o.PositionID = domain.WorkSending, o.Chunks+1, p.ID
	t.releaseHold(o)
	decided.Send = true
	t.logChunk(o, o.Chunks, decided)
	t.logger.Info("work order entering", "work_order_id", o.ID, "deal_id", o.DealID, "position_id", p.ID,
		"symbol", p.Symbol, "rule", rule+1, "chunk_base_qty", plan[0])

	ctx = withWork(ctx, o, o.Chunks, now)
	if err := t.runOpen(ctx, p.UserID, p.ID, nil); err != nil {
		t.logUnfinished(ctx, "first chunk of a work order failed", p.ID, err)
	}
	t.settleFirstChunk(ctx, o, p.ID, rule, size)
}

// entryDecision is the record of a decision on an entry chunk, not sent unless
// the caller says so.
func entryDecision(o *domain.WorkOrder, r pairReading, f domain.Figures, books *openBooks, base decimal.Decimal) execlog.Chunk {
	d := execlog.Chunk{BaseQty: base, Conditions: judgeRules(o.Entry.Rules, f)}
	var longIn, shortIn decimal.NullDecimal
	if books != nil {
		longIn, shortIn = decimal.NewNullDecimal(books.longPredicted), decimal.NewNullDecimal(books.shortPredicted)
	}
	d.Long = logLeg(r.Long, longIn, decimal.NullDecimal{}, nil)
	d.Short = logLeg(r.Short, shortIn, decimal.NullDecimal{}, nil)
	return d
}

// skipEntry holds an entry whose checks refused it, and records the decision
// with the figures at the best prices: no book was read for it.
func (t *Trader) skipEntry(ctx context.Context, o *domain.WorkOrder, r pairReading, reason, detail string) {
	long, short, why := r.Prices(domain.WorkEntry)
	t.skipChunk(o, reason, entryDecision(o, r, r.Figures(domain.WorkEntry, long, short, why), nil, decimal.Zero))
	t.holdWork(ctx, o, reason, detail, t.work.holdBackoff)
}

// settleFirstChunk counts what the open of an order's first chunk made.
func (t *Trader) settleFirstChunk(ctx context.Context, o *domain.WorkOrder, positionID string, rule int, size decimal.Decimal) {
	ctx = context.WithoutCancel(ctx)
	p, err := t.store.GetPosition(ctx, o.UserID, positionID)
	if err != nil || p == nil {
		t.logger.Error("work order: read the position of its first chunk, left for the next start",
			"work_order_id", o.ID, "error", err)
		return
	}
	switch p.Status {
	case domain.PositionStatusPending:
		return // nothing was sent; the next start fails it
	case domain.PositionStatusOpen, domain.PositionStatusOpening, domain.PositionStatusPartiallyOpen:
	default:
		// Failed or closed, which ended the order with it.
		if row, err := t.work.store.GetWorkOrder(ctx, o.UserID, o.ID); err == nil && row != nil &&
			row.State == domain.WorkEnded {
			t.logEnd(ctx, row)
		}
		return
	}
	now, funding := t.work.now().UTC(), t.fundingAPRNow(ctx, o)
	row, err := t.changeWork(ctx, o.ID, t.settle(ctx, func(row *domain.WorkOrder) string {
		phase := row.Phase
		countEntry(row, p, rule, size, legBaseQty(p, "long"), legBaseQty(p, "short"), p.LongEntryPrice, p.ShortEntryPrice, now)
		if row.Progress.EntryChunks == 1 {
			row.Baseline.FundingAPRAtFill = funding
		}
		// A close that was asked for meanwhile has already moved or ended it.
		if phase != domain.WorkEntry || row.State != domain.WorkSending {
			return ""
		}
		switch p.Status {
		case domain.PositionStatusOpening:
			row.EntryEndReason = domain.WorkUnknownOrder
			endOrder(row, domain.WorkUnknownOrder)
			return domain.WorkUnknownOrder
		case domain.PositionStatusPartiallyOpen:
			row.EntryEndReason = domain.WorkLegFailed
			endOrder(row, domain.WorkLegFailed)
			return domain.WorkLegFailed
		}
		row.State = domain.WorkWaiting
		if !entryComplete(row) {
			return ""
		}
		endEntry(row, domain.WorkComplete, true, now)
		return domain.WorkComplete
	}))
	t.settled(ctx, o.ID, row, err)
}

// countEntry adds what a chunk opened to the progress of a row. size is what the
// chunk asked for, in the request's unit, and the rest what it filled.
func countEntry(row *domain.WorkOrder, p *domain.Position, rule int, size, long, short, longPrice, shortPrice decimal.Decimal, now time.Time) {
	matched := decimal.Min(long, short)
	if !matched.IsPositive() {
		return
	}
	done := size
	if p.SizeType == domain.SizeTypeQuantity {
		done = matched
	}
	pr := &row.Progress
	pr.EntryDone = pr.EntryDone.Add(done)
	pr.EntryBaseQty = pr.EntryBaseQty.Add(matched)
	pr.EntryLongValue = pr.EntryLongValue.Add(longPrice.Mul(matched))
	pr.EntryShortValue = pr.EntryShortValue.Add(shortPrice.Mul(matched))
	pr.EntryChunks++
	pr.EntryRule = rule + 1
	if pr.FirstFillAt == nil {
		pr.FirstFillAt = &now
	}
}

// entryComplete reports whether an order has entered its whole size.
func entryComplete(row *domain.WorkOrder) bool {
	req, err := requestOf(row)
	return err == nil && !row.Progress.EntryDone.LessThan(req.RequestedSize)
}

// entryChunk adds a chunk to the position of an order.
func (t *Trader) entryChunk(ctx context.Context, o *domain.WorkOrder, confirmed []int) {
	if o.Entry == nil {
		return
	}
	req, err := requestOf(o)
	if err != nil {
		t.logger.Error("work order: cannot be entered", "work_order_id", o.ID, "error", err)
		t.work.wait(o.ID, t.work.holdBackoff)
		return
	}
	if !t.work.now().Before(o.Entry.ExpiresAt) {
		t.expireEntry(ctx, o)
		return
	}
	release := t.holdPosition(o.PositionID)
	defer release()
	ctx = orderguard.WithPath(ctx, orderguard.PathArmedEntry)
	p, err := t.openPosition(ctx, o.UserID, o.PositionID)
	if err != nil {
		t.work.wait(o.ID, t.work.bookBackoff)
		return // closing, or closed, which ends or moves the order
	}

	// A position that holds less than was entered, or unequal legs, is not added
	// to: something took contracts that the order counts on.
	long, short := legBaseQty(p, "long"), legBaseQty(p, "short")
	if !long.Equal(short) || long.LessThan(o.Progress.EntryBaseQty.Sub(o.Progress.ExitBaseQty)) {
		t.finishEntry(ctx, o, domain.WorkPositionReduced, holdsContracts(p.Status))
		return
	}
	remaining := req.RequestedSize.Sub(o.Progress.EntryDone)
	if !remaining.IsPositive() {
		t.finishEntry(ctx, o, domain.WorkComplete, true)
		return
	}
	for _, leg := range []string{"long", "short"} {
		if _, err := t.tradingExchangeForLeg(ctx, p, leg); err != nil {
			t.holdWork(ctx, o, "credential", fmt.Sprintf("the %s leg cannot be traded: %v", leg, err), t.work.holdBackoff)
			return
		}
	}
	size, base, problem := t.chunkSize(ctx, p, remaining, o.Entry.ChunkSize)
	switch {
	case errors.Is(problem, errRemainderSmall):
		t.finishEntry(ctx, o, domain.WorkRemainderSmall, true)
		return
	case problem != nil:
		t.holdWork(ctx, o, "order_limits", problem.Error(), t.work.holdBackoff)
		return
	}
	if !t.feedReady(ctx, p, orderguard.PathArmedEntry) {
		t.holdWork(ctx, o, "feed_stale", feedStaleDetail, t.work.holdBackoff)
		return
	}
	if !t.work.bookDue(o.LongExchangeID, o.ShortExchangeID) {
		t.work.wait(o.ID, t.work.bookBackoff)
		return
	}
	reading := t.readPair(ctx, o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	books, err := t.checkMaxImpact(ctx, p, base, long, short)
	if err != nil || books == nil {
		if err == nil {
			err = errors.New("the position has no max impact")
		}
		t.skipEntry(ctx, o, reading, "depth", err.Error())
		return
	}
	figures := reading.Figures(domain.WorkEntry, books.longPredicted, books.shortPredicted, "")
	rule := firstHeld(o.Entry.Rules, confirmed, figures)
	decided := entryDecision(o, reading, figures, books, base)
	if rule < 0 {
		t.skipChunk(o, "not_met_at_size", decided)
		t.work.wait(o.ID, t.work.bookBackoff)
		return
	}
	if o.Exit != nil && exitRuleHolds(o.Exit.Rules, reading) {
		t.holdWork(ctx, o, "exit_rule_met", "an exit rule holds, so nothing more is entered", t.work.holdBackoff)
		return
	}

	legs, err := t.chunkLegs(ctx, p, "open", base)
	if err != nil {
		t.holdWork(ctx, o, "credential", err.Error(), t.work.holdBackoff)
		return
	}
	sendCtx, err := t.guard.Approve(ctx, t.increaseRequest(p, legs...))
	if err != nil {
		reason := "order_guard"
		if refusal, ok := orderguard.AsRefusal(err); ok {
			reason += "/" + string(refusal.Rule)
		}
		if orderguard.IsDryRun(err) && t.work.heldBy(o.ID) != reason {
			t.recordDryRun(ctx, []domain.ExchangeOrder{legs[0].record, legs[1].record})
		}
		decided.Reason = reason
		t.skipChunk(o, reason, decided)
		t.holdWork(ctx, o, reason, err.Error(), t.work.holdBackoff)
		return
	}
	now := t.work.now().UTC()
	// The approval is spent whether or not the claim succeeds.
	if !t.claimChunk(ctx, o, domain.WorkEntry, rule, triggerRule, base) {
		return
	}
	t.releaseHold(o)
	decided.Send = true
	t.logChunk(o, o.Chunks, decided)

	ctx, sendCtx = withWork(ctx, o, o.Chunks, now), withWork(sendCtx, o, o.Chunks, now)
	books.predict(&legs[0].record, &legs[1].record)
	if !t.sendChunk(ctx, sendCtx, p, legs, base, true) {
		t.failChunk(ctx, o, domain.WorkEntry)
		return
	}
	t.settleChunk(ctx, o, p, legs, chunkOutcome{phase: domain.WorkEntry, rule: rule, size: size})
}

// claimChunk moves a waiting order in this phase to sending, which only one
// caller can do, with the event that says why.
func (t *Trader) claimChunk(ctx context.Context, o *domain.WorkOrder, phase domain.WorkPhase, rule int,
	trigger string, base decimal.Decimal) bool {
	now := t.work.now().UTC()
	row, err := t.work.store.ChangeWorkOrder(context.WithoutCancel(ctx), o.ID,
		func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
			if row.State != domain.WorkWaiting || row.Phase != phase {
				return nil, store.ErrNoChange
			}
			row.State = domain.WorkSending
			row.Chunks++
			row.HoldReason, row.HoldDetail = "", ""
			number := 0
			if trigger == triggerRule {
				number = rule + 1
			}
			if phase == domain.WorkExit {
				row.Progress.ExitTrigger = trigger
				if trigger == triggerRule {
					row.Progress.ExitRule = number
				}
				if row.Progress.ExitStartedAt == nil {
					row.Progress.ExitStartedAt = &now
				}
			}
			return []domain.DealEvent{workEvent(row, domain.EventWorkChunk, t.workActor(ctx, phase),
				domain.WorkChunkEvent{Phase: phase, Chunk: row.Chunks, Rule: number, Trigger: trigger, BaseQty: base})}, nil
		})
	switch {
	case errors.Is(err, store.ErrNoChange), err == nil && row == nil:
		return false
	case err != nil:
		t.logger.Warn("work order: claim a chunk", "work_order_id", o.ID, "error", err)
		t.work.wait(o.ID, t.work.holdBackoff)
		return false
	}
	o.State, o.Chunks, o.Progress = row.State, row.Chunks, row.Progress
	return true
}
