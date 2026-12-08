package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// unevaluatedWarnPeriod is how often a position whose target and stop-loss
// cannot be checked is warned about again.
const unevaluatedWarnPeriod = time.Minute

// SpreadMonitor subscribes to ticker PubSub events and monitors open spread
// arbitrage positions for auto-close triggers: target convergence, stop-loss
// divergence, and max hold timeout.
//
// Target and stop-loss are compared with domain.ExitSpreadPct, and only when both
// legs' quotes are usable under the trader's quality policy (issues #60, #61). A
// position that cannot be judged is left open and warned about: closing on
// missing data would fire on every feed interruption. Max hold does not depend on
// prices.
type SpreadMonitor struct {
	trader *Trader
	store  store.Store // Redis store for reading tickers
	logger *slog.Logger
	now    func() time.Time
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
		warnedAt: make(map[string]time.Time),
	}
}

// run subscribes to ticker PubSub events and checks open spread positions on
// each update. It also runs a periodic ticker to check for timeouts.
func (m *SpreadMonitor) run(ctx context.Context) error {
	// Subscribe to ticker update channels from all registered exchanges.
	channels := make([]string, 0, len(m.trader.registry.IDs()))
	for _, id := range m.trader.registry.IDs() {
		channels = append(channels, rediskey.TickerPubSub(id))
	}

	if len(channels) == 0 {
		m.logger.Warn("spread monitor: no exchanges, idle")
		<-ctx.Done()
		return ctx.Err()
	}

	pubsub := m.trader.redis.Subscribe(ctx, channels...)
	defer pubsub.Close()

	ch := pubsub.Channel()

	// Debounce ticker events to avoid excessive spread checks.
	const debounceInterval = 2 * time.Second
	ticker := time.NewTicker(debounceInterval)
	defer ticker.Stop()

	// Periodic timeout check: every 30 seconds.
	const timeoutCheckInterval = 30 * time.Second
	timeoutTicker := time.NewTicker(timeoutCheckInterval)
	defer timeoutTicker.Stop()

	pending := false

	m.logger.Info("spread monitor started", "channels", channels)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case _, ok := <-ch:
			if !ok {
				return nil
			}
			pending = true

		case <-ticker.C:
			if !pending {
				continue
			}
			pending = false
			m.checkSpreadPositions(ctx, "")

		case <-timeoutTicker.C:
			m.checkTimeouts(ctx, "")
		}
	}
}

// checkSpreadPositions loads all open spread positions and evaluates their
// current spread against target and stop-loss thresholds.
func (m *SpreadMonitor) checkSpreadPositions(ctx context.Context, userID string) {
	positions, err := m.trader.store.ListPositions(ctx, domain.PositionFilter{
		UserID: userID,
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
	reason, met := p.SpreadCloseReason(exitSpread)
	if !met {
		return
	}

	logger := m.logger.With(
		"position_id", p.ID,
		"symbol", p.Symbol,
		"exit_spread", exitSpread,
		"target_spread", p.TargetSpreadPct,
		"stop_loss_spread", p.StopLossSpreadPct,
	)
	if reason == domain.CloseReasonStopLoss {
		logger.Warn("spread monitor: stop-loss hit, closing position")
	} else {
		logger.Info("spread monitor: target reached, closing position")
	}
	m.triggerClose(ctx, p, reason)
}

// warnUnevaluated says that a position's target and stop-loss are not being
// checked, naming the leg and why, at most once per unevaluatedWarnPeriod.
func (m *SpreadMonitor) warnUnevaluated(p *domain.Position, cause error) {
	now := m.now()
	if last, ok := m.warnedAt[p.ID]; ok && now.Sub(last) < unevaluatedWarnPeriod {
		return
	}
	m.warnedAt[p.ID] = now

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

// checkTimeouts checks open spread positions for max hold duration expiry.
func (m *SpreadMonitor) checkTimeouts(ctx context.Context, userID string) {
	positions, err := m.trader.store.ListPositions(ctx, domain.PositionFilter{
		UserID: userID,
		Status: []domain.PositionStatus{
			domain.PositionStatusOpen,
			domain.PositionStatusPartiallyOpen,
		},
	})
	if err != nil {
		m.logger.Warn("spread monitor: list positions for timeout check", "error", err)
		return
	}

	now := time.Now().UTC()
	for i := range positions {
		p := &positions[i]
		if p.ArbitrageType != domain.ArbitrageTypeSpread {
			continue
		}
		if p.MaxHoldDuration <= 0 || p.OpenedAt == nil {
			continue
		}

		expiry := p.OpenedAt.Add(time.Duration(p.MaxHoldDuration) * time.Second)
		if now.After(expiry) {
			m.logger.Warn("spread monitor: timeout exceeded, closing position",
				"position_id", p.ID,
				"symbol", p.Symbol,
				"opened_at", p.OpenedAt,
				"max_hold_duration", p.MaxHoldDuration,
			)
			m.triggerClose(ctx, p, domain.CloseReasonTimeout)
		}
	}
}

// triggerClose initiates position closure by transitioning to closing status
// and signaling the executor via Redis PubSub.
func (m *SpreadMonitor) triggerClose(ctx context.Context, p *domain.Position, reason domain.CloseReason) {
	// Asked before the position is marked closing, so that a refusal leaves it
	// open rather than bouncing it on every ticker.
	ctx = orderguard.WithPath(ctx, orderguard.PathSpreadMonitor)
	if err := m.trader.guard.AllowReduce(ctx); err != nil {
		m.trader.recordRefusal(ctx, p, fmt.Sprintf("spread monitor close (%s)", reason), err, closeIntents(p)...)
		return
	}

	p.Status = domain.PositionStatusClosing
	p.CloseReason = reason

	if err := m.trader.store.UpdatePosition(ctx, p); err != nil {
		m.logger.Error("spread monitor: update position to closing",
			"position_id", p.ID, "error", err)
		return
	}

	// Signal the executor to close the position.
	m.trader.redis.Publish(ctx, rediskey.UserPositionClosing(p.UserID), p.ID)

	// Also publish a snapshot of the close trigger for debugging.
	payload, _ := json.Marshal(map[string]interface{}{
		"position_id":  p.ID,
		"close_reason": reason,
		"symbol":       p.Symbol,
	})
	m.trader.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), string(payload))

	m.logger.Info("spread monitor: close triggered",
		"position_id", p.ID,
		"close_reason", reason,
	)
}

// reconcileSpreadPositions checks open spread positions during startup.
// Called during the trader's reconciliation phase.
func (m *SpreadMonitor) reconcileSpreadPositions(ctx context.Context) error {
	positions, err := m.trader.store.ListPositions(ctx, domain.PositionFilter{
		UserID: "",
		Status: []domain.PositionStatus{
			domain.PositionStatusOpen,
			domain.PositionStatusPartiallyOpen,
		},
	})
	if err != nil {
		return fmt.Errorf("spread reconcile list positions: %w", err)
	}

	for i := range positions {
		p := &positions[i]
		if p.ArbitrageType != domain.ArbitrageTypeSpread {
			continue
		}

		// Check for timeout first (highest priority during reconciliation).
		if p.MaxHoldDuration > 0 && p.OpenedAt != nil {
			expiry := p.OpenedAt.Add(time.Duration(p.MaxHoldDuration) * time.Second)
			if time.Now().UTC().After(expiry) {
				m.logger.Warn("spread reconcile: timeout expired while offline",
					"position_id", p.ID,
					"symbol", p.Symbol,
				)
				m.triggerClose(ctx, p, domain.CloseReasonTimeout)
				continue
			}
		}

		// Check current spread.
		m.evaluateSpreadPosition(ctx, p)
	}

	return nil
}
