package positionmanager

// Work orders (issue #362): a deal that is entered, and exited, by rules, in
// chunks. What wakes one is in work_evaluator.go, what a chunk does in
// work_entry.go and work_exit.go, and what a start makes of one that was
// stopped in the middle of a chunk in work_recover.go.
//
// The same split as an armed deal's (armed.go):
//   - The evaluator only reads. It judges the rules at the best prices and hands
//     an order to the executor, the one goroutine that sends orders, once a rule
//     has held for confirm_for.
//   - The executor asks everything again, the rules at the size of the chunk,
//     claims the chunk with one conditional write, and sends it. A claimed chunk
//     is never sent again.
//
// An entry chunk opens (orderguard.PathArmedEntry, so it is off unless armed
// entry is switched on) and passes the order guard for both legs before either
// is sent. An exit only reduces (orderguard.PathExitOrder, off by default).
// Neither the kill switch nor a cap holds an exit back.
//
// Books. An entry reads both books for its max impact before every chunk. An
// exit reads them only for a rule that compares the spread, to judge it at the
// size of the chunk: this is the one close that reads a book. A stop-loss, a
// max hold and an operator's close read none and are never held back for depth.
//
// Nothing kept in memory decides anything a restart would decide otherwise: the
// timers that confirm a rule start again, and every order is read from the
// database.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/rulefigures"
	"github.com/zeroclap/gembo/internal/pkg/rulewatch"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// workCheckInterval is how often every order is evaluated, apart from the
	// quotes of its legs.
	workCheckInterval = 2 * time.Second
	// workHoldBackoff is how long an order that something holds is left.
	workHoldBackoff = 10 * time.Second
	// workBookBackoff is how long an order is left whose rule holds at the best
	// prices and not at the size of the chunk.
	workBookBackoff = time.Second
	// workBookSpacing is the least time between two book reads of a venue made to
	// judge a rule, so that waiting orders do not spend the venue's budget.
	workBookSpacing = 500 * time.Millisecond
	// workSummaryEvery is how often a waiting order's record of what it saw is
	// written.
	workSummaryEvery = time.Minute
	// workQueue is how many orders can wait for the executor at once.
	workQueue = 16
	// feedStaleDetail is what is said of an order that the feed gate holds.
	feedStaleDetail = "the position feed is not current"
)

// workAction is what the executor is asked to do with an order.
type workAction int

const (
	workChunk    workAction = iota // send the next chunk, if a rule still holds
	workStopLoss                   // close all: the exit spread reached the stop-loss
	workMaxHold                    // close all: the position was held for its longest time
)

// workSignal hands an order to the executor.
type workSignal struct {
	userID, orderID string
	action          workAction
	// rules are the indexes of the rules that have held long enough.
	rules []int
}

// workOrders is what the evaluator and the executor share. Its maps only spare
// work and repeated records.
type workOrders struct {
	store store.WorkOrderStore
	ready chan workSignal
	now   func() time.Time

	holdBackoff, bookBackoff, bookSpacing time.Duration

	mu      sync.Mutex
	queued  map[string]bool            // handed to the executor, not yet done
	retryAt map[string]time.Time       // a held order is left until then
	held    map[string]workHold        // what each order was last said to be held by
	said    map[string]map[string]bool // the hold reasons on each order's timeline
	bookAt  map[string]time.Time       // venue: the last book read for a rule
	ended   map[string]bool            // whose end the log has
	skipped map[string]string          // why the last decision not to send was
}

// workHold is what holds an order: why, since when it has without a gap, and
// when it was last found to.
type workHold struct {
	reason, detail string
	since, seen    time.Time
}

// WithWorkOrders sets the store of the work orders. Without one, or without
// WithArmedDeals, whose claim the first chunk of an entry is, none is run.
func WithWorkOrders(s store.WorkOrderStore) Option {
	return func(t *Trader) { t.work = newWorkOrders(s) }
}

func newWorkOrders(s store.WorkOrderStore) *workOrders {
	return &workOrders{
		store: s, ready: make(chan workSignal, workQueue), now: time.Now,
		holdBackoff: workHoldBackoff, bookBackoff: workBookBackoff, bookSpacing: workBookSpacing,
		queued: make(map[string]bool), retryAt: make(map[string]time.Time),
		held: make(map[string]workHold), said: make(map[string]map[string]bool),
		bookAt: make(map[string]time.Time), ended: make(map[string]bool), skipped: make(map[string]string),
	}
}

// workReady is the orders the executor is to act on; it blocks forever without
// work orders.
func (t *Trader) workReady() <-chan workSignal {
	if t.work == nil {
		return nil
	}
	return t.work.ready
}

// hand passes an order to the executor, and reports whether it did.
func (w *workOrders) hand(s workSignal) bool {
	w.mu.Lock()
	w.queued[s.orderID] = true
	w.mu.Unlock()
	select {
	case w.ready <- s:
		return true
	default:
		w.done(s.orderID)
		return false
	}
}

func (w *workOrders) done(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.queued, id)
}

// due reports whether an order may be handed to the executor now.
func (w *workOrders) due(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.queued[id] && !w.now().Before(w.retryAt[id])
}

// wait leaves an order for d.
func (w *workOrders) wait(id string, d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.retryAt[id] = w.now().Add(d)
}

// bookDue reports whether the books of these venues may be read for a rule, and
// notes that they are.
func (w *workOrders) bookDue(venues ...string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	for _, v := range venues {
		if now.Sub(w.bookAt[v]) < w.bookSpacing {
			return false
		}
	}
	for _, v := range venues {
		w.bookAt[v] = now
	}
	return true
}

// heldBy is what an order was last said to be held by, empty when nothing.
func (w *workOrders) heldBy(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.held[id].reason
}

// holding is what holds an order, as the rule watcher reads it, or nil.
func (w *workOrders) holding(id string) *rulewatch.Hold {
	w.mu.Lock()
	defer w.mu.Unlock()
	h, ok := w.held[id]
	if !ok {
		return nil
	}
	return &rulewatch.Hold{Reason: h.reason, Detail: h.detail, Since: h.since, Seen: h.seen}
}

// requestOf is the deal's request of an order.
func requestOf(o *domain.WorkOrder) (domain.DealRequest, error) {
	var r domain.DealRequest
	if err := json.Unmarshal(o.Request, &r); err != nil {
		return r, fmt.Errorf("decode the request: %w", err)
	}
	return r, nil
}

// sideOf is the side of the execution log that a phase is.
func sideOf(phase domain.WorkPhase) string {
	if phase == domain.WorkExit {
		return execlog.SideExit
	}
	return execlog.SideEntry
}

// pathOfPhase is the order path a phase sends on.
func pathOfPhase(phase domain.WorkPhase) orderguard.Path {
	if phase == domain.WorkExit {
		return orderguard.PathExitOrder
	}
	return orderguard.PathArmedEntry
}

// termsOf are the rules of the phase an order is in, how long one must hold
// before a chunk, and false when it has none.
func termsOf(o *domain.WorkOrder) (rules []domain.Rule, confirm time.Duration, ok bool) {
	var ms int64
	switch {
	case o.Phase == domain.WorkEntry && o.Entry != nil:
		rules, ms = o.Entry.Rules, o.Entry.ConfirmForMs
	case o.Phase == domain.WorkExit && o.Exit != nil:
		rules, ms = o.Exit.Rules, o.Exit.ConfirmForMs
	default:
		return nil, 0, false
	}
	return rules, time.Duration(ms) * time.Millisecond, true
}

// pairReading is both legs, as read for one judgement.
type pairReading = rulefigures.Pair

// readPair reads what rules are judged on.
func (t *Trader) readPair(ctx context.Context, symbol, longID, shortID string) pairReading {
	return rulefigures.Read(ctx, t.marketStore, t.quality, t.work.now(), symbol, longID, shortID)
}

// judgeRules is every condition of every rule as f has it.
func judgeRules(rules []domain.Rule, f domain.Figures) []execlog.Condition {
	var out []execlog.Condition
	for i, r := range rules {
		for j, c := range r.Conditions {
			value, unknown, met := c.Judge(f)
			out = append(out, execlog.Condition{
				Rule: i + 1, Condition: j, Figure: string(c.Figure), Op: string(c.Op), Limit: c.Limit,
				Value: value, Unknown: unknown, Met: met,
			})
		}
	}
	return out
}

// mayHold reports whether a rule that was judged at the best prices may hold at
// the size of a chunk: every condition holds, or is one that the worse average
// fill of a size can only make true. A spread going in is never better at a size
// than at the best prices, and coming out never cheaper, so only "below" going
// in and "above" coming out can be met at a size and not at the best.
func mayHold(side string, r domain.Rule, f domain.Figures) bool {
	for _, c := range r.Conditions {
		value, _, met := c.Judge(f)
		if met {
			continue
		}
		worseIsMet := c.Figure == domain.FigureSpread && value.Valid &&
			c.Op.Above() == (side == execlog.SideExit)
		if !worseIsMet {
			return false
		}
	}
	return len(r.Conditions) > 0
}

// comparesSpread reports whether any condition of the rule is on the spread.
func comparesSpread(r domain.Rule) bool {
	for _, c := range r.Conditions {
		if c.Figure == domain.FigureSpread {
			return true
		}
	}
	return false
}

// firstHeld is the first of the confirmed rules that holds in f, or -1.
func firstHeld(rules []domain.Rule, confirmed []int, f domain.Figures) int {
	for _, i := range confirmed {
		if i < len(rules) && rules[i].Met(f) {
			return i
		}
	}
	return -1
}

// workEvent is an event of the deal of o.
func workEvent(o *domain.WorkOrder, kind domain.DealEventKind, actor domain.Actor, payload any) domain.DealEvent {
	e := dealevent.OfDeal(&domain.Deal{ID: o.DealID, UserID: o.UserID}, kind, actor, payload)
	e.PositionID = o.PositionID
	return e
}

// workActor is who position-manager is when it acts for an order's phase.
func (t *Trader) workActor(ctx context.Context, phase domain.WorkPhase) domain.Actor {
	return actorFrom(orderguard.WithPath(ctx, pathOfPhase(phase)))
}

// changeWork writes a change of the order, and returns it as it then is. A change
// that asks for nothing is not an error.
func (t *Trader) changeWork(ctx context.Context, id string, change store.WorkOrderChange) (*domain.WorkOrder, error) {
	o, err := t.work.store.ChangeWorkOrder(context.WithoutCancel(ctx), id, change)
	if errors.Is(err, store.ErrNoChange) {
		return o, nil
	}
	return o, err
}

// holdWork leaves an order for backoff and says what holds it: on the order, on
// the deal's timeline once for each reason, and in the execution log when the
// reason changes.
func (t *Trader) holdWork(ctx context.Context, o *domain.WorkOrder, reason, detail string, backoff time.Duration) {
	w := t.work
	w.wait(o.ID, backoff)

	w.mu.Lock()
	h, now := w.held[o.ID], w.now()
	changed := h.reason != reason
	// A hold that was gone for a while and is back has lasted since now.
	if changed || now.Sub(h.seen) > rulewatch.HoldCurrent {
		h = workHold{reason: reason, since: now}
	}
	h.detail, h.seen = detail, now
	w.held[o.ID] = h
	said := w.said[o.ID][reason]
	w.mu.Unlock()
	if !changed {
		return
	}

	t.logger.Info("work order held, it waits", "work_order_id", o.ID, "deal_id", o.DealID, "phase", o.Phase,
		"reason", reason, "detail", detail)
	t.logHold(o, true, reason, detail, 0)
	actor := t.workActor(ctx, o.Phase)
	_, err := t.changeWork(ctx, o.ID, func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
		if row.State == domain.WorkEnded {
			return nil, store.ErrNoChange
		}
		row.HoldReason, row.HoldDetail = reason, detail
		if said {
			return nil, nil
		}
		return []domain.DealEvent{workEvent(row, domain.EventWorkHeld, actor,
			domain.WorkHeldEvent{Phase: row.Phase, Reason: reason, Detail: detail})}, nil
	})
	if err != nil {
		t.logger.Warn("work order: record a hold", "work_order_id", o.ID, "error", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.said[o.ID] == nil {
		w.said[o.ID] = make(map[string]bool)
	}
	w.said[o.ID][reason] = true
}

// releaseHold notes that an order is no longer held: a chunk of it goes out.
func (t *Trader) releaseHold(o *domain.WorkOrder) {
	w := t.work
	w.mu.Lock()
	h, held := w.held[o.ID]
	delete(w.held, o.ID)
	delete(w.retryAt, o.ID)
	w.mu.Unlock()
	if held {
		t.logHold(o, false, h.reason, "", w.now().Sub(h.since))
	}
}

// endEntry ends the entry of a row: what is held goes on to the exit rules when
// there are any and held says the position can be exited by them, and else the
// order ends.
func endEntry(row *domain.WorkOrder, reason string, held bool, now time.Time) {
	row.EntryEndReason = reason
	row.Progress.EntryEndedAt = &now
	row.HoldReason, row.HoldDetail = "", ""
	if row.Exit != nil && held {
		row.Phase, row.State = domain.WorkExit, domain.WorkWaiting
		return
	}
	endOrder(row, reason)
}

// endOrder ends a row.
func endOrder(row *domain.WorkOrder, reason string) {
	row.State, row.EndReason = domain.WorkEnded, reason
	row.HoldReason, row.HoldDetail = "", ""
}

// endedEvent is the event of an entry, or of an order, that row has just ended.
func (t *Trader) endedEvent(ctx context.Context, row *domain.WorkOrder, phase domain.WorkPhase, reason string) domain.DealEvent {
	return workEvent(row, domain.EventWorkEnded, t.workActor(ctx, phase), domain.WorkEndedEvent{
		Phase: phase, Reason: reason, Exit: row.State != domain.WorkEnded,
		Summary: domain.SummarizeWork(row, phase),
	})
}

// settle is the change that writes what a chunk made of an order: apply changes
// the row, and returns why when that ended the order or its entry.
func (t *Trader) settle(ctx context.Context, apply func(row *domain.WorkOrder) (ended string)) store.WorkOrderChange {
	return func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
		phase := row.Phase
		reason := apply(row)
		if reason == "" {
			return nil, nil
		}
		return []domain.DealEvent{t.endedEvent(ctx, row, phase, reason)}, nil
	}
}

// settled notes the end of an order that a write of what a chunk made ended.
func (t *Trader) settled(ctx context.Context, id string, row *domain.WorkOrder, err error) {
	switch {
	case err != nil:
		t.logger.Error("work order: record what a chunk made, left for the next start", "work_order_id", id, "error", err)
	case row != nil && row.State == domain.WorkEnded:
		t.logger.Info("work order ended", "work_order_id", row.ID, "deal_id", row.DealID, "reason", row.EndReason)
		t.logEnd(ctx, row)
	}
}

// fundingAPRNow is the funding of the order's pair as it reads, null when it
// cannot be read: it is recorded to judge an order by, and decides nothing.
func (t *Trader) fundingAPRNow(ctx context.Context, o *domain.WorkOrder) decimal.NullDecimal {
	reading := t.readPair(context.WithoutCancel(ctx), o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	if _, apr, why := reading.FundingAPR(); why == "" {
		return decimal.NewNullDecimal(apr)
	}
	return decimal.NullDecimal{}
}

// noteEndFunding records on an order that has ended what its pair's funding was
// then, and returns the order as it is.
func (t *Trader) noteEndFunding(ctx context.Context, o *domain.WorkOrder) *domain.WorkOrder {
	if o.Baseline.FundingAPRAtEnd.Valid {
		return o
	}
	apr := t.fundingAPRNow(ctx, o)
	if !apr.Valid {
		return o
	}
	row, err := t.changeWork(ctx, o.ID, func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
		if row.State != domain.WorkEnded || row.Baseline.FundingAPRAtEnd.Valid {
			return nil, store.ErrNoChange
		}
		row.Baseline.FundingAPRAtEnd = apr
		return nil, nil
	})
	if err != nil || row == nil {
		t.logger.Warn("work order: record the funding at its end", "work_order_id", o.ID, "error", err)
		return o
	}
	return row
}

// finishEntry ends the entry of an order that is waiting in it, outside of a
// chunk, for a reason that needs no order to be sent.
func (t *Trader) finishEntry(ctx context.Context, o *domain.WorkOrder, reason string, held bool) {
	t.finishWork(ctx, o.ID, func(row *domain.WorkOrder) (string, bool) {
		if row.State != domain.WorkWaiting || row.Phase != domain.WorkEntry {
			return "", false
		}
		endEntry(row, reason, held, t.work.now().UTC())
		return reason, true
	})
}

// finishWork ends an order, or its entry, with its event and, when the order
// ended, its record in the log. end changes the row and returns the reason, or
// false to leave it.
func (t *Trader) finishWork(ctx context.Context, id string, end func(*domain.WorkOrder) (string, bool)) {
	row, err := t.changeWork(ctx, id, func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
		phase := row.Phase
		reason, ok := end(row)
		if !ok {
			return nil, store.ErrNoChange
		}
		return []domain.DealEvent{t.endedEvent(ctx, row, phase, reason)}, nil
	})
	if err != nil {
		t.logger.Warn("work order: end it", "work_order_id", id, "error", err)
		return
	}
	t.settled(ctx, id, row, nil)
}
