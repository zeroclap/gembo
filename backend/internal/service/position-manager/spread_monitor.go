package positionmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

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
	// warnedAt is when each position that could not be evaluated was last warned
	// about. Only the goroutine that checks positions touches it.
	warnedAt map[string]time.Time
}

// newSpreadMonitor creates a new SpreadMonitor. Only used internally by the Trader.
func newSpreadMonitor(t *Trader, st store.Store) *SpreadMonitor {
	return &SpreadMonitor{
		trader:   t,
		store:    st,
		logger:   t.logger.With("component", "spread-monitor"),
		now:      time.Now,
		interval: spreadCheckInterval,
		warnedAt: make(map[string]time.Time),
	}
}

// run checks open spread positions until ctx is cancelled. It polls instead of
// waiting for ticker updates, so that max hold still expires, and an unevaluated
// position is still warned about, while no quotes arrive.
func (m *SpreadMonitor) run(ctx context.Context) error {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	m.logger.Info("spread monitor started", "interval", m.interval)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			m.checkPositions(ctx)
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
			m.triggerClose(ctx, p, domain.CloseReasonTimeout, exit,
				"opened_at", p.OpenedAt, "max_hold_duration", p.MaxHoldDuration)
			continue
		}
		m.evaluateSpreadPosition(ctx, p)
	}
}

// evaluateSpreadPosition closes a position whose exit spread has reached its
// target or its stop-loss.
func (m *SpreadMonitor) evaluateSpreadPosition(ctx context.Context, p *domain.Position) {
	if !p.HasSpreadThresholds() {
		return
	}

	longTicker, err := m.store.GetTicker(ctx, p.LongExchangeID, p.Symbol)
	if err != nil {
		m.warnUnevaluated(p, &domain.LegQuoteError{Leg: "long", Err: err})
		return
	}
	shortTicker, err := m.store.GetTicker(ctx, p.ShortExchangeID, p.Symbol)
	if err != nil {
		m.warnUnevaluated(p, &domain.LegQuoteError{Leg: "short", Err: err})
		return
	}

	exitSpread, err := domain.ExitSpreadPct(longTicker, shortTicker, m.now(), m.trader.quality)
	if err != nil {
		m.warnUnevaluated(p, err)
		return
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
		m.triggerClose(ctx, p, reason, exit, "exit_spread", exitSpread,
			"target_spread", p.TargetSpreadPct, "stop_loss_spread", p.StopLossSpreadPct)
	}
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

// triggerClose marks a position closing and signals the executor. exit is what
// the market showed, recorded with the mark; why is logged with a close that
// goes ahead.
func (m *SpreadMonitor) triggerClose(ctx context.Context, p *domain.Position, reason domain.CloseReason,
	exit domain.ExitSnapshot, why ...any) {
	// The reactor and size changes write positions too. Wait out the event the
	// reactor is handling, leave a position whose size is changing to a later
	// check, and write to the position as it is now, not as it was listed.
	t := m.trader
	t.reactMu.Lock()
	defer t.reactMu.Unlock()
	if _, held := t.held.Load(p.ID); held {
		return
	}
	id := p.ID
	p, err := t.store.GetPosition(ctx, p.UserID, id)
	if err != nil {
		m.logger.Error("spread monitor: get position to close", "position_id", id, "error", err)
		return
	}
	if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) ||
		p.CloseReason == domain.CloseReasonFailed {
		return
	}

	// Held while either leg's position feed is not current: the monitor closes a
	// position on the belief that both its legs are held (feed_gate.go). This is
	// asked first, so that a hold writes nothing to the position; the next check
	// asks again. Closing it by hand is not held.
	if !t.feedReady(ctx, p, orderguard.PathSpreadMonitor) {
		return
	}

	// Asked before the position is marked closing, so that a refusal leaves it
	// open rather than bouncing it on every check.
	ctx = orderguard.WithPath(ctx, orderguard.PathSpreadMonitor)
	if err := t.guard.AllowReduce(ctx); err != nil {
		t.recordRefusal(ctx, p, fmt.Sprintf("spread monitor close (%s)", reason), err, nil, closeIntents(p)...)
		return
	}

	p.Status = domain.PositionStatusClosing
	p.CloseReason = reason

	requested := t.event(ctx, p, domain.EventCloseRequested,
		domain.CloseRequestedEvent{Reason: reason, Exit: &exit})
	if err := t.store.UpdatePosition(ctx, p, requested); err != nil {
		m.logger.Error("spread monitor: update position to closing",
			"position_id", p.ID, "error", err)
		return
	}

	// Signal the executor to close the position.
	t.redis.Publish(ctx, rediskey.UserPositionClosing(p.UserID), p.ID)

	level := slog.LevelWarn
	if reason == domain.CloseReasonTargetReached {
		level = slog.LevelInfo
	}
	m.logger.Log(ctx, level, "spread monitor: close triggered",
		append([]any{"position_id", p.ID, "symbol", p.Symbol, "close_reason", reason}, why...)...)
}
