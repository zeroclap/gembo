package positionmanager

// The rule watcher (issue #371) puts in a user's inbox what is news of an entry
// or exit by rules that has not happened: a rule is close, something holds the
// order, a stop-loss or max hold has not closed, or the rules cannot be judged.
// internal/pkg/rulewatch decides what is news and internal/pkg/notify says it;
// what did happen is told from the deal events.
//
// It only tells. It holds no exchange client, guard or executor, so it can send
// no order and change none, and nothing waits for it: the evaluator and the
// executor neither call it nor read what it stores.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/rulefigures"
	"github.com/zeroclap/gembo/internal/pkg/rulewatch"
	"github.com/zeroclap/gembo/internal/store"
)

// ruleCheckInterval is how often the orders are judged.
const ruleCheckInterval = 5 * time.Second

// WithRuleWatch sets the store of what was told of the work orders. Without
// one, or without WithWorkOrders, nothing is told of an order that waits.
func WithRuleWatch(s store.WorkWatchStore) Option {
	return func(t *Trader) { t.ruleWatch = s }
}

type ruleWatcher struct {
	orders interface {
		ListActiveWorkOrders(ctx context.Context) ([]domain.WorkOrder, error)
	}
	positions interface {
		GetPosition(ctx context.Context, userID, positionID string) (*domain.Position, error)
	}
	quotes rulefigures.Reader
	store  store.WorkWatchStore
	// holding is what holds an order, as the executor last found it.
	holding  func(orderID string) *rulewatch.Hold
	quality  domain.QualityPolicy
	logger   *slog.Logger
	now      func() time.Time
	interval time.Duration
	// loggedAt is when each kind of fault was last logged.
	loggedAt map[string]time.Time
}

func newRuleWatcher(t *Trader) *ruleWatcher {
	return &ruleWatcher{
		orders:    t.work.store,
		positions: t.store,
		quotes:    t.marketStore,
		store:     t.ruleWatch,
		holding:   t.work.holding,
		quality:   t.quality,
		logger:    t.logger.With("component", "rule-watcher"),
		now:       func() time.Time { return t.work.now() },
		interval:  ruleCheckInterval,
		loggedAt:  map[string]time.Time{},
	}
}

// run checks every interval until ctx is cancelled.
func (w *ruleWatcher) run(ctx context.Context) error {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	w.logger.Info("rule watcher started", "interval", w.interval)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			w.check(ctx)
		}
	}
}

// check judges every order that has not ended once and tells what is news.
func (w *ruleWatcher) check(ctx context.Context) {
	orders, err := w.orders.ListActiveWorkOrders(ctx)
	if err != nil {
		w.fault(ctx, "orders", "list work orders", err)
		return
	}
	if len(orders) == 0 {
		return
	}
	ids := make([]string, len(orders))
	users := make([]string, 0, len(orders))
	seen := map[string]bool{}
	for i := range orders {
		ids[i] = orders[i].ID
		if u := orders[i].UserID; !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
	}
	// Without the distances or what was told, nothing can be judged news: the
	// next check reads both again.
	distances, err := w.store.ListRuleWarningDistances(ctx, users)
	if err != nil {
		w.fault(ctx, "distances", "read the users' distances", err)
		return
	}
	watches, err := w.store.ListWorkWatches(ctx, ids)
	if err != nil {
		w.fault(ctx, "watches", "read what was told", err)
		return
	}
	kept := make(map[string]domain.WorkWatch, len(watches))
	for _, ww := range watches {
		kept[ww.WorkOrderID] = ww
	}
	for i := range orders {
		o := &orders[i]
		before, ok := kept[o.ID]
		if !ok {
			before = domain.WorkWatch{WorkOrderID: o.ID, UserID: o.UserID}
		}
		w.checkOrder(ctx, o, before, distances[o.UserID])
	}
}

// orderAsRead is an order's observation and what its messages are made of.
type orderAsRead struct {
	rulewatch.Observation
	unknown []notify.UnknownFigure
	// stopUnread is that the stop-loss cannot be checked; trigger, spread and
	// limit are of a reached stop-loss or max hold.
	stopUnread    bool
	trigger       string
	spread, limit decimal.NullDecimal
}

// checkOrder judges one order, and stores what changed of what is told of it.
func (w *ruleWatcher) checkOrder(ctx context.Context, o *domain.WorkOrder, before domain.WorkWatch,
	distances domain.RuleWarningDistances) {
	read, ok := w.read(ctx, o)
	if !ok {
		return
	}
	read.Distances = distances
	now := w.now().UTC()
	state, said := rulewatch.Step(before.State, read.Observation, now)
	if !rulewatch.Changed(before.State, state) {
		return
	}

	about := notify.WorkOrder{
		UserID: o.UserID, DealID: o.DealID, PositionID: o.PositionID, Symbol: o.Symbol,
		LongVenue: o.LongExchangeID, ShortVenue: o.ShortExchangeID, Phase: o.Phase,
	}
	ns := make([]domain.Notification, 0, len(said))
	for _, s := range said {
		n, err := render(about, o, read, s, now)
		if err == nil {
			err = notify.Prepare(&n)
		}
		if err != nil {
			// Not remembered, so it is tried again.
			w.fault(ctx, "render", "render a message", err)
			return
		}
		ns = append(ns, n)
	}
	after := before
	after.State = state
	if err := w.store.SaveWorkWatch(ctx, after, ns...); err != nil {
		w.fault(ctx, "save", "store what is told", err)
		return
	}
	for _, n := range ns {
		w.logger.Info("work order told", "work_order_id", o.ID, "deal_id", o.DealID, "topic", n.Topic)
	}
}

// read observes an order, and is false for one that there is nothing to judge
// of now: a chunk of it is out, or its position is opening or closing.
func (w *ruleWatcher) read(ctx context.Context, o *domain.WorkOrder) (orderAsRead, bool) {
	var read orderAsRead
	if o.State != domain.WorkWaiting {
		return read, false
	}
	rules, _, ok := termsOf(o)
	if !ok {
		return read, false
	}
	var p *domain.Position
	if o.PositionID != "" {
		var err error
		if p, err = w.positions.GetPosition(ctx, o.UserID, o.PositionID); err != nil {
			w.fault(ctx, "position", "read a position", err)
			return read, false
		}
		if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) {
			return read, false
		}
	}
	now := w.now()
	reading := rulefigures.Read(ctx, w.quotes, w.quality, now, o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	figures := reading.AtBest(o.Phase)
	read.Phase, read.Rules, read.Figures, read.Chunks = o.Phase, rules, figures, o.Chunks
	read.Hold = w.holding(o.ID)

	unknown := map[domain.Figure]bool{}
	note := func(figure domain.Figure, why string) {
		if !unknown[figure] {
			unknown[figure] = true
			read.unknown = append(read.unknown, notify.UnknownFigure{Figure: figure, Why: why})
		}
	}
	for _, r := range rules {
		for _, c := range r.Conditions {
			if value, why, _ := c.Judge(figures); !value.Valid {
				note(c.Figure, why)
			}
		}
	}

	// The stop-loss and max hold act in both phases, once something is held.
	if p != nil && o.Exit != nil {
		if stop := o.Exit.StopLossSpreadPct; !stop.IsZero() {
			long, short, why := reading.Prices(domain.WorkExit)
			spread := domain.ExitSpreadOf(long, short)
			switch {
			case why != "" || !spread.Valid:
				if why == "" {
					why = "no_price"
				}
				read.stopUnread = true
				note(domain.FigureSpread, why)
			case spread.Decimal.GreaterThanOrEqual(stop):
				read.Overdue = true
				read.trigger, read.spread = domain.ChunkByStopLoss, spread
				read.limit = decimal.NewNullDecimal(stop)
			}
		}
		if hold := time.Duration(o.Exit.MaxHoldMs) * time.Millisecond; !read.Overdue && hold > 0 &&
			o.Exit.AtMaxHold != domain.AtMaxHoldKeep {
			start := o.Progress.FirstFillAt
			if start == nil {
				start = p.OpenedAt
			}
			if start != nil && now.Sub(*start) >= hold {
				read.Overdue, read.trigger = true, domain.ChunkByMaxHold
			}
		}
	}
	read.Blind = len(read.unknown) > 0
	return read, true
}

// render writes the message of one thing to tell. Each has a key of its own,
// so that the same telling is stored once.
func render(about notify.WorkOrder, o *domain.WorkOrder, read orderAsRead, s rulewatch.Said,
	now time.Time) (domain.Notification, error) {
	key := func(what string) string {
		return fmt.Sprintf("work:%s:%s:%s:%d", o.ID, o.Phase, what, s.Times)
	}
	switch s.Kind {
	case rulewatch.Close:
		rule := read.Rules[s.Rule-1]
		figures := make([]notify.RuleFigure, len(rule.Conditions))
		for i, c := range rule.Conditions {
			value, _, met := c.Judge(read.Figures)
			figures[i] = notify.RuleFigure{Figure: c.Figure, Op: c.Op, Limit: c.Limit, Value: value, Met: met}
		}
		return notify.RuleClose(about, s.Rule, rule.String(), figures, key(fmt.Sprintf("close:%d", s.Rule)), now), nil
	case rulewatch.Held:
		h := read.Hold
		return notify.Stuck(about, h.Reason, h.Detail, h.Since, key("held"), now), nil
	case rulewatch.Overdue:
		var reason, detail string
		// What holds it is said only while it is still there.
		if h := read.Hold; h != nil && rulewatch.Stuck(h.Reason) && now.Sub(h.Seen) <= rulewatch.HoldCurrent {
			reason, detail = h.Reason, h.Detail
		}
		return notify.Overdue(about, read.trigger, reason, detail, read.spread, read.limit, key("overdue"), now), nil
	case rulewatch.Blind:
		return notify.Blind(about, read.unknown, read.stopUnread, key("blind"), now), nil
	}
	return domain.Notification{}, errors.New("unknown kind " + fmt.Sprint(s.Kind))
}

// fault logs a fault that may last, at most once a minute for each kind. A stop
// is not a fault.
func (w *ruleWatcher) fault(ctx context.Context, kind, doing string, err error) {
	if ctx.Err() != nil {
		return
	}
	now := w.now()
	if now.Sub(w.loggedAt[kind]) < riskFaultEvery {
		return
	}
	w.loggedAt[kind] = now
	w.logger.Warn("rule watcher: "+doing, "error", err)
}
