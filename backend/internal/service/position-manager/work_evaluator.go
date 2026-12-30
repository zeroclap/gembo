package positionmanager

// What wakes a work order (work.go says what it is). As the armed evaluator
// (armed_evaluator.go), two things:
//
//   - A tick, every workCheckInterval, reads the orders that have not ended from
//     the database, evaluates each, and rebuilds the set that is watched for
//     quotes, and the subscription that goes with it. An entry that ran out, a
//     max hold, a change of a funding rate and a quote that was missed wait for
//     it, and after a restart it is the first to look.
//   - A quote of a leg of a watched order (rediskey.TickerSymbolPubSub), at most
//     once per min_symbol_interval each.
//
// It only reads and writes the order itself: it ends one that ran out, and hands
// one that has something to send to the executor. The executor asks everything
// again, so an evaluation of a copy that is up to a tick old sends nothing.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// workQuoteBuffer is how many messages the subscription holds while the
// evaluator is busy. A message that finds it full is dropped, and the tick
// covers it.
const workQuoteBuffer = 1 << 12

// workEvaluator decides when the work orders are evaluated.
type workEvaluator struct {
	trader  *Trader
	logger  *slog.Logger
	minEval time.Duration
	// ticks wakes the evaluator to evaluate every order. Nil is every
	// workCheckInterval; a test gives it ticks of its own.
	ticks <-chan time.Time
	// open makes the subscription to the ticker channels, with none subscribed.
	// Nil is no subscription: the orders are evaluated on the tick only.
	open openChannels

	// What follows is the evaluator's own, touched only by the goroutine that runs it.
	sub        channelSubscription
	quotes     <-chan *goredis.Message
	watched    map[string]*workWatch // by work order ID
	byChannel  map[string][]*workWatch
	subscribed map[string]bool
}

// workWatch is an order that is evaluated.
type workWatch struct {
	order    domain.WorkOrder // as it was last listed
	channels []string
	quoted   bool
	last     time.Time
	// since is when each rule was first seen to hold; terms identifies the
	// rules it, and track, are of.
	since  map[int]time.Time
	terms  string
	track  ruleTracker
	warned time.Time // that its stop-loss cannot be judged
}

// termsKey identifies the rules that are being confirmed and followed.
func termsKey(phase domain.WorkPhase, rules []domain.Rule) string {
	key := string(phase)
	for _, r := range rules {
		key += fmt.Sprintf("|%s %t", r, r.AllAtOnce)
	}
	return key
}

func newWorkEvaluator(t *Trader) *workEvaluator {
	return &workEvaluator{
		trader: t, logger: t.logger.With("component", "work-evaluator"), minEval: t.eventInterval(),
		open: func(ctx context.Context) channelSubscription {
			if t.redis == nil {
				return nil
			}
			return t.redis.Subscribe(ctx)
		},
		watched: make(map[string]*workWatch), byChannel: make(map[string][]*workWatch),
		subscribed: make(map[string]bool),
	}
}

// runWorkEvaluator evaluates the work orders until ctx is cancelled.
func (t *Trader) runWorkEvaluator(ctx context.Context) error { return newWorkEvaluator(t).run(ctx) }

func (e *workEvaluator) run(ctx context.Context) error {
	ticks := e.ticks
	if ticks == nil {
		tick := time.NewTicker(workCheckInterval)
		defer tick.Stop()
		ticks = tick.C
	}
	wake := time.NewTimer(time.Hour)
	wake.Stop()
	defer wake.Stop()

	if e.open != nil {
		if e.sub = e.open(ctx); e.sub != nil {
			defer func() { _ = e.sub.Close() }()
			e.quotes = e.sub.Channel(goredis.WithChannelSize(workQuoteBuffer))
		}
	}
	e.logger.Info("work order evaluator started", "interval", workCheckInterval, "on_quotes", e.sub != nil)

	for {
		if next := e.evaluateQuoted(ctx); next.IsZero() {
			wake.Stop()
		} else {
			wake.Reset(max(next.Sub(e.trader.work.now()), 0))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
			e.tick(ctx)
		case msg, ok := <-e.quotes:
			if !ok {
				e.logger.Warn("the ticker subscription ended; work orders are evaluated on the tick only")
				e.quotes = nil
				continue
			}
			e.quote(msg.Channel)
			e.drainQuotes()
		case <-wake.C:
		}
	}
}

func (e *workEvaluator) drainQuotes() {
	for range maxQuoteDrain {
		select {
		case msg, ok := <-e.quotes:
			if !ok {
				return
			}
			e.quote(msg.Channel)
		default:
			return
		}
	}
}

func (e *workEvaluator) quote(channel string) {
	for _, w := range e.byChannel[channel] {
		w.quoted = true
	}
}

// tick reads the orders, watches those that have not ended and nothing else, and
// evaluates each.
func (e *workEvaluator) tick(ctx context.Context) {
	t := e.trader
	orders, err := t.work.store.ListActiveWorkOrders(ctx)
	if err != nil {
		e.logger.Warn("work orders: list", "error", err)
		return
	}
	listed := make(map[string]bool, len(orders))
	for i := range orders {
		o := &orders[i]
		listed[o.ID] = true
		if w, ok := e.watched[o.ID]; ok {
			w.order = *o
			continue
		}
		channels := []string{rediskey.TickerSymbolPubSub(o.LongExchangeID, o.Symbol)}
		if short := rediskey.TickerSymbolPubSub(o.ShortExchangeID, o.Symbol); short != channels[0] {
			channels = append(channels, short)
		}
		e.watched[o.ID] = &workWatch{order: *o, channels: channels}
	}
	for id, w := range e.watched {
		if listed[id] {
			continue
		}
		delete(e.watched, id)
		e.ended(ctx, w.order)
	}
	e.reconcile(ctx)
	for _, w := range e.watched {
		e.evaluate(ctx, w)
	}
}

// ended records in the log the end of an order that left the list: a close or a
// cancel ended it, in the database.
func (e *workEvaluator) ended(ctx context.Context, o domain.WorkOrder) {
	row, err := e.trader.work.store.GetWorkOrder(ctx, o.UserID, o.ID)
	if err != nil || row == nil || row.State != domain.WorkEnded {
		return
	}
	e.trader.logEnd(ctx, row)
}

// reconcile makes the subscription hold the legs of the watched orders.
func (e *workEvaluator) reconcile(ctx context.Context) {
	byChannel := make(map[string][]*workWatch, len(e.byChannel))
	for _, w := range e.watched {
		for _, ch := range w.channels {
			byChannel[ch] = append(byChannel[ch], w)
		}
	}
	e.byChannel = byChannel
	if e.sub == nil {
		return
	}
	var add, drop []string
	for ch := range byChannel {
		if !e.subscribed[ch] {
			add = append(add, ch)
		}
	}
	for ch := range e.subscribed {
		if _, ok := byChannel[ch]; !ok {
			drop = append(drop, ch)
		}
	}
	slices.Sort(add)
	if len(add) > 0 {
		if err := e.sub.Subscribe(ctx, add...); err != nil {
			e.logger.Warn("work orders: subscribe to ticker channels", "channels", len(add), "error", err)
		} else {
			for _, ch := range add {
				e.subscribed[ch] = true
			}
		}
	}
	if len(drop) > 0 {
		if err := e.sub.Unsubscribe(ctx, drop...); err != nil {
			e.logger.Warn("work orders: unsubscribe from ticker channels", "channels", len(drop), "error", err)
		}
		for _, ch := range drop {
			delete(e.subscribed, ch)
		}
	}
}

// evaluateQuoted evaluates each watched order that has a quote waiting and has
// not been evaluated for minEval, and returns when the next that is waiting is
// due.
func (e *workEvaluator) evaluateQuoted(ctx context.Context) (next time.Time) {
	for _, w := range e.watched {
		if !w.quoted {
			continue
		}
		if due := w.last.Add(e.minEval); e.trader.work.now().Before(due) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		e.evaluate(ctx, w)
	}
	return next
}

// evaluate judges an order on what the stores hold now.
func (e *workEvaluator) evaluate(ctx context.Context, w *workWatch) {
	t := e.trader
	w.quoted = false
	w.last = t.work.now()
	o := w.order
	if o.State != domain.WorkWaiting {
		return
	}
	now := w.last
	if o.Phase == domain.WorkEntry && o.Entry != nil && !now.Before(o.Entry.ExpiresAt) {
		t.expireEntry(ctx, &o)
		return
	}
	rules, confirm, ok := termsOf(&o)
	if !ok {
		return
	}

	var p *domain.Position
	if o.PositionID != "" {
		var err error
		if p, err = t.store.GetPosition(ctx, o.UserID, o.PositionID); err != nil {
			e.logger.Warn("work orders: read a position", "work_order_id", o.ID, "error", err)
			return
		}
		// A close or a change is under way, which the write of it settles.
		if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) {
			return
		}
	}
	reading := t.readPair(ctx, o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	if p != nil && o.Exit != nil && e.limits(ctx, w, p, reading) {
		return
	}

	side := sideOf(o.Phase)
	long, short, why := reading.Prices(o.Phase)
	figures := reading.Figures(o.Phase, long, short, why)
	// Rules that were changed are confirmed and followed from the start.
	if key := termsKey(o.Phase, rules); w.terms != key || w.since == nil {
		w.since, w.terms, w.track = make(map[int]time.Time), key, ruleTracker{}
	}
	t.follow(&o, &w.track, rules, judgeRules(rules, figures))

	var confirmed []int
	for i, r := range rules {
		if !mayHold(side, r, figures) {
			delete(w.since, i)
			continue
		}
		if w.since[i].IsZero() {
			w.since[i] = now
		}
		if now.Sub(w.since[i]) >= confirm {
			confirmed = append(confirmed, i)
		}
	}
	if len(confirmed) == 0 || !t.work.due(o.ID) {
		return
	}
	// Nothing is entered while the position would be exited.
	if o.Phase == domain.WorkEntry && p != nil && o.Exit != nil && exitRuleHolds(o.Exit.Rules, reading) {
		t.holdWork(ctx, &o, "exit_rule_met", "an exit rule holds, so nothing more is entered", t.work.holdBackoff)
		return
	}
	t.work.hand(workSignal{userID: o.UserID, orderID: o.ID, action: workChunk, rules: confirmed})
}

// exitRuleHolds reports whether any exit rule holds at the best prices.
func exitRuleHolds(rules []domain.Rule, reading pairReading) bool {
	long, short, why := reading.Prices(domain.WorkExit)
	return domain.FirstMet(rules, reading.Figures(domain.WorkExit, long, short, why)) >= 0
}

// limits acts on the stop-loss and the max hold of an order whose position is
// held, and reports whether either is reached. Neither waits to be confirmed,
// and neither reads a book.
func (e *workEvaluator) limits(ctx context.Context, w *workWatch, p *domain.Position, reading pairReading) bool {
	t, o := e.trader, w.order
	now := t.work.now()
	if stop := o.Exit.StopLossSpreadPct; !stop.IsZero() {
		long, short, why := reading.Prices(domain.WorkExit)
		spread := domain.ExitSpreadOf(long, short)
		switch {
		case why != "" || !spread.Valid:
			if now.Sub(w.warned) >= unevaluatedWarnPeriod {
				w.warned = now
				e.logger.Warn("work orders: the stop-loss is not being checked", "work_order_id", o.ID,
					"position_id", p.ID, "reason", why)
			}
		case spread.Decimal.GreaterThanOrEqual(stop):
			if t.work.due(o.ID) {
				t.work.hand(workSignal{userID: o.UserID, orderID: o.ID, action: workStopLoss})
			}
			return true
		}
	}
	if o.Exit.MaxHoldMs <= 0 {
		return false
	}
	start := o.Progress.FirstFillAt
	if start == nil {
		start = p.OpenedAt
	}
	if start == nil || now.Sub(*start) < time.Duration(o.Exit.MaxHoldMs)*time.Millisecond {
		return false
	}
	if o.Exit.AtMaxHold == domain.AtMaxHoldKeep {
		t.finishWork(ctx, o.ID, func(row *domain.WorkOrder) (string, bool) {
			if row.State != domain.WorkWaiting {
				return "", false
			}
			if row.Phase == domain.WorkEntry {
				row.EntryEndReason = domain.WorkKeptAtMaxHold
			}
			row.Progress.ExitTrigger = triggerMaxHold
			endOrder(row, domain.WorkKeptAtMaxHold)
			return domain.WorkKeptAtMaxHold, true
		})
		return true
	}
	if t.work.due(o.ID) {
		t.work.hand(workSignal{userID: o.UserID, orderID: o.ID, action: workMaxHold})
	}
	return true
}
