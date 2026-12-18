package positionmanager

// The spread monitor closes an open spread position that has reached its target,
// its stop-loss or its max hold. Two things wake it (issue #251):
//
//   - A poll, every spreadCheckInterval, lists the open spread positions and checks
//     each. It is the only thing that looks at max hold, which no quote changes, and
//     at a position that cannot be judged, which it warns about. It is also the
//     backstop of everything below: it rebuilds what the monitor watches from the
//     database, so that a position the monitor was never told of is watched, one
//     that closed without it hearing is dropped, and a quote that was never
//     delivered is still acted on.
//   - A quote of either leg of a position that is watched. The monitor subscribes
//     to the ticker channel of each leg's symbol (rediskey.TickerSymbolPubSub, which
//     market-data-collector publishes each ticker on), and evaluates the positions
//     of a channel when a message arrives, at most once per min_symbol_interval for
//     each position (a quote that arrives sooner is evaluated when the interval is
//     over, from the newest quote, so that the one that crosses a threshold is not
//     lost). A message is only the cause: the quotes are read from the store, as
//     the poll reads them, and judged by the one function, evaluateSpreadPosition.
//
// What it watches: a position that is open or partially open, a spread position
// with a target or a stop-loss, whose close has not failed. The executor tells the
// monitor when it opens or closes one (note), so that its subscriptions change at
// once, and the poll sets them right at the next check. Nothing in memory decides
// anything: the set is rebuilt from the database at every poll, and a restart
// starts with none until the first one.
//
// What a quote cannot do that the poll could not:
//   - It does not read opportunities. An exit depends on tickers and never on
//     arbitrage-worker.
//   - It does not close a position the guard, the feed gate or the executor would
//     not. It calls the same triggerClose, which is asked of the same things in the
//     same order, and the executor takes one request at a time. A position is
//     marked closing under a lock, and only if it is open, so that no position gets
//     a second close request however many quotes see its target met.
//   - It does not ask again for a close that was not requested. A close that is
//     held (the feed is not current, the guard says no, the position's size is
//     changing) is asked for again by the poll, not by every quote, so that a hold
//     that lasts costs what it did before.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const (
	// spreadCheckInterval is how often open spread positions are checked.
	spreadCheckInterval = 2 * time.Second
	// unevaluatedWarnPeriod is how often a position whose target and stop-loss
	// cannot be checked is warned about again.
	unevaluatedWarnPeriod = time.Minute
	// spreadQuoteBuffer is how many messages the subscription holds while the
	// monitor is busy, such as while it closes a position. A message that finds it
	// full is dropped, and the poll covers it.
	spreadQuoteBuffer = 1 << 12
	// maxQuoteDrain is the most messages read between two looks at the rest of the
	// loop, so that a busy stream cannot hold up the poll.
	maxQuoteDrain = 4096
	// spreadNotes is how many changes of position the executor can tell the monitor
	// of before it has read them. One that finds it full is dropped, and the poll
	// covers it.
	spreadNotes = 64
)

// channelSubscription is a subscription to Pub/Sub channels that are added and
// dropped as what is watched changes (the spread monitor's ticker channels, the
// armed evaluator's pair channels): what it uses of a *goredis.PubSub.
type channelSubscription interface {
	Subscribe(ctx context.Context, channels ...string) error
	Unsubscribe(ctx context.Context, channels ...string) error
	Channel(opts ...goredis.ChannelOption) <-chan *goredis.Message
	Close() error
}

// spreadOutcome is what an evaluation of a position came to.
type spreadOutcome int

const (
	// spreadWaits is that neither threshold is met, or the position cannot be judged.
	spreadWaits spreadOutcome = iota
	// spreadClosing is that the position was marked closing and the executor told.
	spreadClosing
	// spreadHeld is that a threshold is met and no close was requested: the feed is
	// not current, the guard refused, the size is changing, or the position is no
	// longer open.
	spreadHeld
)

// SpreadMonitor closes open spread arbitrage positions on target convergence,
// stop-loss divergence or max hold timeout. It leaves alone a position whose
// close, or whose open's rollback, failed: only an operator closes that one.
//
// Target and stop-loss are compared with domain.ExitSpreadPct, and only when both
// legs' quotes are usable under the trader's quality policy (issues #60, #61). A
// position that cannot be judged is left open and warned about: closing on
// missing data would fire on every feed interruption. Max hold does not depend on
// prices.
type SpreadMonitor struct {
	trader   *Trader
	store    store.Store // Redis store for reading tickers
	logger   *slog.Logger
	now      func() time.Time
	interval time.Duration
	// minEval is the least time between two evaluations of one position on a quote.
	minEval time.Duration
	// warnedAt is when each position that could not be evaluated was last warned
	// about. Only the goroutine that runs the monitor touches it.
	warnedAt map[string]time.Time

	// open makes the subscription to the ticker channels, with none subscribed.
	open openChannels
	// notes is how the executor tells the monitor that a position opened or closed.
	notes chan domain.Position
	// What follows is the monitor's own, touched only by run's goroutine.
	sub     channelSubscription
	quotes  <-chan *goredis.Message // nil until run reads them, and once they stop
	watched map[string]*watching    // by position ID
	// byChannel is the watched positions of each ticker channel, and subscribed
	// the channels that the subscription holds.
	byChannel  map[string][]*watching
	subscribed map[string]bool
}

// watching is a position the monitor evaluates on its legs' quotes.
type watching struct {
	// position is as it was last listed or announced. Its target, stop-loss and
	// venues do not change; whatever does is read again by triggerClose.
	position domain.Position
	channels []string
	// quoted is that a leg has a quote that no evaluation has read.
	quoted bool
	// last is when the position was last evaluated, by a quote or by the poll.
	last time.Time
	// quietUntil is the time before which a quote does not evaluate the position:
	// the poll asks again for a close that was held.
	quietUntil time.Time
}

// openChannels makes a subscription. A test gives the monitor one whose messages it
// sends.
type openChannels func(ctx context.Context) channelSubscription

// newSpreadMonitor creates a new SpreadMonitor. Only used internally by the Trader.
func newSpreadMonitor(t *Trader, st store.Store) *SpreadMonitor {
	return &SpreadMonitor{
		trader:   t,
		store:    st,
		logger:   t.logger.With("component", "spread-monitor"),
		now:      time.Now,
		interval: spreadCheckInterval,
		minEval:  t.eventInterval(),
		warnedAt: make(map[string]time.Time),
		open: func(ctx context.Context) channelSubscription {
			// No channel yet: the monitor adds them as it learns of positions.
			return t.redis.Subscribe(ctx)
		},
		notes:      make(chan domain.Position, spreadNotes),
		watched:    make(map[string]*watching),
		byChannel:  make(map[string][]*watching),
		subscribed: make(map[string]bool),
	}
}

// note tells the monitor that a position was just written with the status it has
// now, so that it is watched if it is open and dropped if it is not. It never
// waits: a note that cannot be taken is left to the poll.
func (m *SpreadMonitor) note(p *domain.Position) {
	if m == nil || p.ArbitrageType != domain.ArbitrageTypeSpread {
		return
	}
	select {
	case m.notes <- *p:
	default:
	}
}

// run checks open spread positions until ctx is cancelled: on the poll, and on a
// quote of a position that is watched. The poll is not only the backstop of the
// quotes: max hold expires, and an unevaluated position is warned about, while no
// quotes arrive.
func (m *SpreadMonitor) run(ctx context.Context) error {
	poll := time.NewTicker(m.interval)
	defer poll.Stop()
	wake := time.NewTimer(time.Hour)
	wake.Stop()
	defer wake.Stop()

	m.sub = m.open(ctx)
	defer func() { _ = m.sub.Close() }()
	m.quotes = m.sub.Channel(goredis.WithChannelSize(spreadQuoteBuffer))

	m.logger.Info("spread monitor started", "interval", m.interval, "min_quote_interval", m.minEval)

	for {
		// The quotes that are waiting and are due are evaluated before anything
		// else is read; what is not due is waited for.
		if next := m.evaluateQuoted(ctx); next.IsZero() {
			wake.Stop()
		} else {
			wake.Reset(max(next.Sub(m.now()), 0))
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
			m.checkPositions(ctx)
		case p := <-m.notes:
			m.apply(ctx, p)
		case msg, ok := <-m.quotes:
			if !ok {
				// The poll goes on alone.
				m.logger.Warn("the ticker subscription ended; positions are checked on the poll only")
				m.quotes = nil
				continue
			}
			m.quote(msg.Channel)
			m.drainQuotes()
		case <-wake.C:
		}
	}
}

// drainQuotes reads the messages that are waiting, up to maxQuoteDrain, so that
// the quotes that arrived together are evaluated together.
func (m *SpreadMonitor) drainQuotes() {
	for range maxQuoteDrain {
		select {
		case msg, ok := <-m.quotes:
			if !ok {
				return // run sees the end when it next reads
			}
			m.quote(msg.Channel)
		default:
			return
		}
	}
}

// quote notes that the legs on channel have a new quote.
func (m *SpreadMonitor) quote(channel string) {
	for _, w := range m.byChannel[channel] {
		w.quoted = true
	}
}

// evaluateQuoted evaluates each watched position that has a quote waiting and has
// not been evaluated for minEval, and returns when the next that is waiting is
// due, or the zero time if none is.
func (m *SpreadMonitor) evaluateQuoted(ctx context.Context) (next time.Time) {
	dropped := false
	for id, w := range m.watched {
		if !w.quoted {
			continue
		}
		due := w.last.Add(m.minEval)
		if w.quietUntil.After(due) {
			due = w.quietUntil
		}
		if m.now().Before(due) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		if m.evaluate(ctx, w) == spreadClosing {
			delete(m.watched, id)
			dropped = true
		}
	}
	if dropped {
		m.reconcile(ctx)
	}
	return next
}

// evaluate judges a watched position on the quotes in the store and notes that it
// has been: whatever quote was waiting is read by it.
func (m *SpreadMonitor) evaluate(ctx context.Context, w *watching) spreadOutcome {
	w.quoted = false
	w.last = m.now()
	outcome := m.evaluateSpreadPosition(ctx, &w.position)
	if outcome == spreadHeld {
		w.quietUntil = w.last.Add(m.interval)
	}
	return outcome
}

// watchable reports whether a position is judged on its legs' quotes: a spread
// position that is open and whose close has not failed, with a target or a
// stop-loss. One with only a max hold depends on no price.
func watchable(p *domain.Position) bool {
	return p.ArbitrageType == domain.ArbitrageTypeSpread &&
		(p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen) &&
		p.CloseReason != domain.CloseReasonFailed &&
		p.HasSpreadThresholds()
}

// watch starts watching p, or takes its latest state if it is already.
func (m *SpreadMonitor) watch(p *domain.Position) {
	if w, ok := m.watched[p.ID]; ok {
		w.position = *p
		return
	}
	channels := []string{rediskey.TickerSymbolPubSub(p.LongExchangeID, p.Symbol)}
	if short := rediskey.TickerSymbolPubSub(p.ShortExchangeID, p.Symbol); short != channels[0] {
		channels = append(channels, short)
	}
	m.watched[p.ID] = &watching{position: *p, channels: channels}
}

// apply takes what the executor told of a position: it is watched if it is open,
// and dropped if it is not.
func (m *SpreadMonitor) apply(ctx context.Context, p domain.Position) {
	if watchable(&p) {
		m.watch(&p)
	} else {
		delete(m.watched, p.ID)
	}
	m.reconcile(ctx)
}

// sync makes the watched positions those of the list that are watchable.
func (m *SpreadMonitor) sync(positions []domain.Position) {
	listed := make(map[string]bool, len(positions))
	for i := range positions {
		if p := &positions[i]; watchable(p) {
			listed[p.ID] = true
			m.watch(p)
		}
	}
	for id := range m.watched {
		if !listed[id] {
			delete(m.watched, id)
		}
	}
}

// reconcile makes the subscription hold the legs of the watched positions and
// nothing else: it subscribes what is missing and drops what no position needs. A
// subscription that cannot be made is tried again at the next call, which the
// poll makes.
func (m *SpreadMonitor) reconcile(ctx context.Context) {
	byChannel := make(map[string][]*watching, len(m.byChannel))
	for _, w := range m.watched {
		for _, ch := range w.channels {
			byChannel[ch] = append(byChannel[ch], w)
		}
	}
	m.byChannel = byChannel
	if m.sub == nil {
		return // not running: nothing is subscribed to
	}

	var add, drop []string
	for ch := range byChannel {
		if !m.subscribed[ch] {
			add = append(add, ch)
		}
	}
	for ch := range m.subscribed {
		if _, ok := byChannel[ch]; !ok {
			drop = append(drop, ch)
		}
	}
	if len(add) > 0 {
		if err := m.sub.Subscribe(ctx, add...); err != nil {
			m.logger.Warn("spread monitor: subscribe to ticker channels", "channels", len(add), "error", err)
		} else {
			for _, ch := range add {
				m.subscribed[ch] = true
			}
		}
	}
	if len(drop) > 0 {
		if err := m.sub.Unsubscribe(ctx, drop...); err != nil {
			m.logger.Warn("spread monitor: unsubscribe from ticker channels", "channels", len(drop), "error", err)
		}
		// A message of a channel nobody watches is ignored, so a channel that could
		// not be left is as good as left.
		for _, ch := range drop {
			delete(m.subscribed, ch)
		}
	}
}

// checkPositions closes the open spread positions that have reached their max
// hold, their target or their stop-loss.
func (m *SpreadMonitor) checkPositions(ctx context.Context) {
	positions, err := m.trader.store.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{
			domain.PositionStatusOpen,
			domain.PositionStatusPartiallyOpen,
		},
	})
	if err != nil {
		m.logger.Warn("spread monitor: list positions", "error", err)
		return
	}

	// What is watched is what the database lists, whatever the monitor was told
	// since the last check, and what it could not subscribe to is tried again.
	m.sync(positions)
	defer m.reconcile(ctx)

	for i := range positions {
		p := &positions[i]
		if p.ArbitrageType != domain.ArbitrageTypeSpread {
			continue
		}
		if p.CloseReason == domain.CloseReasonFailed {
			if m.warnDue(p.ID) {
				m.logger.Warn("spread monitor: not closing a position whose close failed; close it by hand",
					"position_id", p.ID, "symbol", p.Symbol, "error", p.ErrorMessage)
			}
			continue
		}
		if p.MaxHoldDuration > 0 && p.OpenedAt != nil &&
			m.now().After(p.OpenedAt.Add(time.Duration(p.MaxHoldDuration)*time.Second)) {
			exit := m.exitSnapshot(domain.ExitTrigger{
				Rule:      domain.TriggerTimeout,
				Observed:  decimal.NewFromInt(int64(m.now().Sub(*p.OpenedAt) / time.Second)),
				Threshold: decimal.NewFromInt(p.MaxHoldDuration),
			})
			if m.triggerClose(ctx, p, domain.CloseReasonTimeout, exit,
				"opened_at", p.OpenedAt, "max_hold_duration", p.MaxHoldDuration) {
				delete(m.watched, p.ID)
			}
			continue
		}
		// A position that is watched is evaluated as a quote would: the poll
		// reads what a quote waiting has to say, and is the one that asks again
		// for a close that was held.
		if w, ok := m.watched[p.ID]; ok {
			if m.evaluate(ctx, w) == spreadClosing {
				delete(m.watched, p.ID)
			}
			continue
		}
		m.evaluateSpreadPosition(ctx, p)
	}
}

// evaluateSpreadPosition closes a position whose exit spread has reached its
// target or its stop-loss. The poll and a quote both call it, and it reads the
// quotes from the store each time: nothing that decides is kept.
func (m *SpreadMonitor) evaluateSpreadPosition(ctx context.Context, p *domain.Position) spreadOutcome {
	if !p.HasSpreadThresholds() {
		return spreadWaits
	}

	longTicker, err := m.store.GetTicker(ctx, p.LongExchangeID, p.Symbol)
	if err != nil {
		m.warnUnevaluated(p, &domain.LegQuoteError{Leg: "long", Err: err})
		return spreadWaits
	}
	shortTicker, err := m.store.GetTicker(ctx, p.ShortExchangeID, p.Symbol)
	if err != nil {
		m.warnUnevaluated(p, &domain.LegQuoteError{Leg: "short", Err: err})
		return spreadWaits
	}

	exitSpread, err := domain.ExitSpreadPct(longTicker, shortTicker, m.now(), m.trader.quality)
	if err != nil {
		m.warnUnevaluated(p, err)
		return spreadWaits
	}
	if reason, met := p.SpreadCloseReason(exitSpread); met {
		trigger := domain.ExitTrigger{Rule: domain.TriggerTargetReached, Observed: exitSpread, Threshold: p.TargetSpreadPct}
		if reason == domain.CloseReasonStopLoss {
			trigger.Rule, trigger.Threshold = domain.TriggerStopLoss, p.StopLossSpreadPct
		}
		exit := m.exitSnapshot(trigger)
		exit.ExitSpreadPct = decimal.NewNullDecimal(exitSpread)
		exit.Quotes = map[string]domain.QuoteTimes{
			p.LongExchangeID:  domain.QuoteTimesOf(*longTicker),
			p.ShortExchangeID: domain.QuoteTimesOf(*shortTicker),
		}
		if m.triggerClose(ctx, p, reason, exit, "exit_spread", exitSpread,
			"target_spread", p.TargetSpreadPct, "stop_loss_spread", p.StopLossSpreadPct) {
			return spreadClosing
		}
		return spreadHeld
	}
	return spreadWaits
}

// exitSnapshot is what the monitor held when a rule fired. It reads nothing
// more: a close waits on no snapshot.
func (m *SpreadMonitor) exitSnapshot(trigger domain.ExitTrigger) domain.ExitSnapshot {
	return domain.ExitSnapshot{TakenAt: m.now().UTC(), Source: domain.ExitInHand, Trigger: &trigger}
}

// warnDue reports whether a position may be warned about again, at most once per
// unevaluatedWarnPeriod, and notes that it is being.
func (m *SpreadMonitor) warnDue(id string) bool {
	now := m.now()
	if last, ok := m.warnedAt[id]; ok && now.Sub(last) < unevaluatedWarnPeriod {
		return false
	}
	m.warnedAt[id] = now
	return true
}

// warnUnevaluated says that a position's target and stop-loss are not being
// checked, naming the leg and why.
func (m *SpreadMonitor) warnUnevaluated(p *domain.Position, cause error) {
	if !m.warnDue(p.ID) {
		return
	}

	attrs := []any{"position_id", p.ID, "symbol", p.Symbol}
	var legErr *domain.LegQuoteError
	if errors.As(cause, &legErr) {
		exchangeID := p.LongExchangeID
		if legErr.Leg == "short" {
			exchangeID = p.ShortExchangeID
		}
		attrs = append(attrs, "leg", legErr.Leg, "exchange", exchangeID)
		cause = legErr.Err
	}
	m.logger.Warn("spread monitor: target and stop-loss not evaluated", append(attrs, "error", cause)...)
}

// triggerClose marks a position closing and signals the executor, and reports
// whether it did. exit is what the market showed, recorded with the mark; why is
// logged with a close that goes ahead. A position that is not open as it is now,
// one whose size is changing, one the feed gate or the guard holds, is left as it
// is: a close is requested for a position at most once, however many evaluations
// find its threshold met.
func (m *SpreadMonitor) triggerClose(ctx context.Context, p *domain.Position, reason domain.CloseReason,
	exit domain.ExitSnapshot, why ...any) bool {
	// The reactor and size changes write positions too. Wait out the event the
	// reactor is handling, leave a position whose size is changing to a later
	// check, and write to the position as it is now, not as it was listed.
	t := m.trader
	t.reactMu.Lock()
	defer t.reactMu.Unlock()
	if _, held := t.held.Load(p.ID); held {
		return false
	}
	id := p.ID
	p, err := t.store.GetPosition(ctx, p.UserID, id)
	if err != nil {
		m.logger.Error("spread monitor: get position to close", "position_id", id, "error", err)
		return false
	}
	if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) ||
		p.CloseReason == domain.CloseReasonFailed {
		return false
	}

	// Held while either leg's position feed is not current: the monitor closes a
	// position on the belief that both its legs are held (feed_gate.go). This is
	// asked first, so that a hold writes nothing to the position; the next check
	// asks again. Closing it by hand is not held.
	if !t.feedReady(ctx, p, orderguard.PathSpreadMonitor) {
		return false
	}

	// Asked before the position is marked closing, so that a refusal leaves it
	// open rather than bouncing it on every check.
	ctx = orderguard.WithPath(ctx, orderguard.PathSpreadMonitor)
	if err := t.guard.AllowReduce(ctx); err != nil {
		t.recordRefusal(ctx, p, fmt.Sprintf("spread monitor close (%s)", reason), err, nil, closeIntents(p)...)
		return false
	}

	p.Status = domain.PositionStatusClosing
	p.CloseReason = reason

	requested := t.event(ctx, p, domain.EventCloseRequested,
		domain.CloseRequestedEvent{Reason: reason, Exit: &exit})
	if err := t.store.UpdatePosition(ctx, p, requested); err != nil {
		m.logger.Error("spread monitor: update position to closing",
			"position_id", p.ID, "error", err)
		return false
	}

	// Signal the executor to close the position.
	t.redis.Publish(ctx, rediskey.UserPositionClosing(p.UserID), p.ID)

	level := slog.LevelWarn
	if reason == domain.CloseReasonTargetReached {
		level = slog.LevelInfo
	}
	m.logger.Log(ctx, level, "spread monitor: close triggered",
		append([]any{"position_id", p.ID, "symbol", p.Symbol, "close_reason", reason}, why...)...)
	return true
}
