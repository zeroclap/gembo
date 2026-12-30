package positionmanager

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// stuckOpeningThreshold is the minimum age of an "opening" position before
// reconciliation considers it stuck. Positions newer than this are skipped
// because they might still be actively handled by the executor.
const stuckOpeningThreshold = 5 * time.Minute

// reconcileOnStartup fetches the current exchange state for all active
// positions and reconciles any discrepancies that occurred while the trader
// was down. It runs synchronously before the main loops start, ensuring the
// DB reflects reality before the WebSocket-driven reactor takes over.
//
// Three phases:
//  1. Open/partially_open positions: fetch exchange state via REST, detect
//     closures and partial closes, react through the existing reactor logic.
//  2. Stuck "opening" positions: check what was actually filled on exchanges,
//     complete or rollback accordingly.
//  3. Stuck "closing" positions: re-run the close flow (idempotent).
func (t *Trader) reconcileOnStartup(ctx context.Context) error {
	t.logger.Info("reconcile: starting position reconciliation on startup")

	// First, orders whose result was left open: the phases below read what the
	// order records say (issue #67).
	if err := t.resolveOrders(ctx); err != nil {
		t.logger.Error("reconcile: resolve open orders failed, continuing", "error", err)
	}
	// Then the fills they found that no write of a position has had, so that the
	// records say what the venues hold before the two are compared (issue #362).
	if err := t.applyFoundFills(ctx); err != nil {
		t.logger.Error("reconcile: apply found fills failed, continuing", "error", err)
	}

	if err := t.reconcileOpenPositions(ctx); err != nil {
		return fmt.Errorf("reconcile open positions: %w", err)
	}

	if err := t.recoverStuckOpening(ctx); err != nil {
		return fmt.Errorf("recover stuck opening: %w", err)
	}

	if err := t.recoverStuckClosing(ctx); err != nil {
		return fmt.Errorf("recover stuck closing: %w", err)
	}

	// Last, as the positions it counts on are now what the venues hold.
	if err := t.recoverWorkOrders(ctx); err != nil {
		t.logger.Error("reconcile: work orders failed, continuing", "error", err)
	}

	t.logger.Info("reconcile: position reconciliation complete")
	return nil
}

// ---------------------------------------------------------------------------
// Phase 1: reconcile open/partially_open positions
// ---------------------------------------------------------------------------

// reconcileOpenPositions loads all open/partially_open positions and checks
// each leg's actual state on the exchange via REST. Any drift (full close,
// partial close, state changes) is processed through the existing reactor
// logic to maintain consistency.
func (t *Trader) reconcileOpenPositions(ctx context.Context) error {
	ctx = orderguard.WithPath(ctx, orderguard.PathReconcile)
	positions, err := t.store.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{
			domain.PositionStatusOpen,
			domain.PositionStatusPartiallyOpen,
		},
	})
	if err != nil {
		return fmt.Errorf("list positions: %w", err)
	}

	if len(positions) == 0 {
		t.logger.Info("reconcile: no open positions to reconcile")
		return nil
	}

	t.logger.Info("reconcile: reconciling open positions", "count", len(positions))

	for i := range positions {
		p := &positions[i]
		t.reconcilePosition(ctx, p)
	}

	return nil
}

// reconcilePosition fetches the actual exchange state for both legs of a
// position and processes any detected drift through the reactor pipeline.
//
// Both legs are fetched BEFORE processing events to capture a consistent
// snapshot of exchange state. This prevents reconciliation actions (e.g.
// rebalance on leg A) from altering leg B's exchange state before we read it.
func (t *Trader) reconcilePosition(ctx context.Context, p *domain.Position) {
	logger := t.logger.With("position_id", p.ID, "symbol", p.Symbol)

	// Snapshot both legs via REST before taking any action.
	longEvent := t.fetchLegState(ctx, p, "long", p.LongExchangeID, p.Symbol, logger)
	shortEvent := t.fetchLegState(ctx, p, "short", p.ShortExchangeID, p.Symbol, logger)
	if longEvent != nil {
		longEvent.UserID = p.UserID
		longEvent.CredentialID = p.LongCredentialID
	}
	if shortEvent != nil {
		shortEvent.UserID = p.UserID
		shortEvent.CredentialID = p.ShortCredentialID
	}

	if longEvent != nil {
		logger.Info("reconcile: processing long leg",
			"exchange", longEvent.ExchangeID,
			"contracts", longEvent.Contracts,
			"contract_size", longEvent.ContractSize,
			"base_qty", longEvent.BaseQty,
			"side", longEvent.Side,
		)
		if err := t.handlePositionEvent(ctx, longEvent); err != nil {
			logger.Error("reconcile: handle long leg event", "error", err)
		}
	}

	if shortEvent != nil {
		logger.Info("reconcile: processing short leg",
			"exchange", shortEvent.ExchangeID,
			"contracts", shortEvent.Contracts,
			"contract_size", shortEvent.ContractSize,
			"base_qty", shortEvent.BaseQty,
			"side", shortEvent.Side,
		)
		if err := t.handlePositionEvent(ctx, shortEvent); err != nil {
			logger.Error("reconcile: handle short leg event", "error", err)
		}
	}
}

// fetchLegState calls FetchPosition via REST for a single exchange+symbol and
// converts the result into an ExchangePositionEvent. Returns nil if the fetch
// fails (the WebSocket reactor will catch up once it starts).
func (t *Trader) fetchLegState(
	ctx context.Context,
	p *domain.Position,
	leg string,
	exchangeID, symbol string,
	logger *slog.Logger,
) *domain.ExchangePositionEvent {
	exch, err := t.tradingExchangeForLeg(ctx, p, leg)
	if err != nil {
		logger.Warn("reconcile: exchange not in trading registry",
			"exchange", exchangeID, "error", err)
		return nil
	}

	pos, err := exch.FetchPosition(ctx, symbol)
	if err != nil {
		logger.Warn("reconcile: fetch position failed, skipping leg",
			"exchange", exchangeID, "error", err)
		return nil
	}

	contractSize, csErr := t.contractSizeFor(ctx, exchangeID, symbol)
	if csErr != nil {
		contractSize = oneContractSize
		logger.Warn("reconcile: resolve contract size failed, using 1",
			"exchange", exchangeID,
			"symbol", symbol,
			"error", csErr,
		)
	}
	return readEvent(exchangeID, symbol, pos, contractSize)
}

// readEvent is the event of a position read from its venue just now, with every
// figure the venue states. A nil position, or one of no contracts, is closed.
func readEvent(exchangeID, symbol string, pos *base.ExchangePosition, contractSize decimal.Decimal) *domain.ExchangePositionEvent {
	event := &domain.ExchangePositionEvent{
		ExchangeID:   exchangeID,
		Symbol:       symbol,
		ContractSize: contractSize,
		Timestamp:    time.Now().UTC(),
		// Read from the venue just now, so not subject to the position feed (issue #68).
		Source: domain.PositionEventSourceReconcile,
	}

	if pos == nil || pos.Contracts.IsZero() {
		// No position on exchange — treat as fully closed.
		event.Contracts = decimal.Zero
		event.BaseQty = decimal.Zero
		event.Side = domain.PositionSideNone
		return event
	}

	event.Side = pos.Side
	event.Contracts = pos.Contracts
	event.BaseQty = contractsToBaseQty(pos.Contracts, contractSize)
	event.EntryPrice = pos.EntryPrice
	event.MarkPrice = pos.MarkPrice
	event.LiquidationPrice = pos.LiquidationPrice
	event.UnrealizedPnL = pos.UnrealizedPnL
	event.Leverage = pos.Leverage
	event.MarginMode = pos.MarginMode
	event.Notional = pos.Notional
	event.InitialMargin = pos.InitialMargin
	event.MaintenanceMargin = pos.MaintenanceMargin
	event.MarginRatio = pos.MarginRatio
	event.Collateral = pos.Collateral
	event.AdlQuantile = pos.AdlQuantile
	return event
}

// ---------------------------------------------------------------------------
// Phase 2: recover stuck "opening" positions
// ---------------------------------------------------------------------------

// recoverStuckOpening finds positions stuck in "opening" status (the app died
// during executeOpen) and resolves them by checking the actual exchange state.
//
// Outcomes:
//   - Both legs present on exchange → complete to "open"
//   - Only one leg present → rollback that leg, mark "failed"
//   - No legs present → mark "failed"
//
// Positions newer than stuckOpeningThreshold are skipped — they may still be
// actively handled by the executor.
func (t *Trader) recoverStuckOpening(ctx context.Context) error {
	ctx = orderguard.WithPath(ctx, orderguard.PathReconcile)
	positions, err := t.store.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{domain.PositionStatusOpening},
	})
	if err != nil {
		return fmt.Errorf("list opening positions: %w", err)
	}

	if len(positions) == 0 {
		return nil
	}

	t.logger.Info("reconcile: checking stuck opening positions", "count", len(positions))

	for i := range positions {
		p := &positions[i]

		if time.Since(p.CreatedAt) < stuckOpeningThreshold {
			t.logger.Debug("reconcile: opening position too recent, skipping",
				"position_id", p.ID, "age", time.Since(p.CreatedAt))
			continue
		}

		t.recoverOpeningPosition(ctx, p)
	}

	return nil
}

// recoverOpeningPosition inspects the exchange state for a stuck "opening"
// position and either completes it or rolls it back.
func (t *Trader) recoverOpeningPosition(ctx context.Context, p *domain.Position) {
	logger := t.logger.With("position_id", p.ID, "symbol", p.Symbol)
	logger.Warn("reconcile: recovering stuck opening position")

	longExch, longErr := t.tradingExchangeForLeg(ctx, p, "long")
	shortExch, shortErr := t.tradingExchangeForLeg(ctx, p, "short")

	if longErr != nil || shortErr != nil {
		// A venue may hold a leg. "opening" counts against the order guard's
		// caps, and is looked at again at the next start.
		err := buildLegError(longErr, shortErr)
		logger.Error("reconcile: exchange not available for recovery", "error", err)
		p.ErrorMessage = fmt.Sprintf("reconcile opening: exchange unavailable, to be checked at the next start: %v", err)
		t.persistAndPublish(ctx, p)
		return
	}

	longPos, longFetchErr := longExch.FetchPosition(ctx, p.Symbol)
	shortPos, shortFetchErr := shortExch.FetchPosition(ctx, p.Symbol)

	if longFetchErr != nil || shortFetchErr != nil {
		// Transient fetch error — don't fail the position, try again next restart.
		logger.Error("reconcile: fetch position failed during opening recovery",
			"long_err", longFetchErr, "short_err", shortFetchErr)
		return
	}

	longHas := longPos != nil && longPos.Contracts.GreaterThan(decimal.Zero)
	shortHas := shortPos != nil && shortPos.Contracts.GreaterThan(decimal.Zero)

	longContractSize, lcsErr := t.contractSizeFor(ctx, p.LongExchangeID, p.Symbol)
	if lcsErr != nil {
		longContractSize = oneContractSize
		logger.Warn("reconcile: resolve long contract size failed, using 1", "error", lcsErr)
	}
	shortContractSize, scsErr := t.contractSizeFor(ctx, p.ShortExchangeID, p.Symbol)
	if scsErr != nil {
		shortContractSize = oneContractSize
		logger.Warn("reconcile: resolve short contract size failed, using 1", "error", scsErr)
	}

	switch {
	case longHas && shortHas:
		// Both legs filled — complete the opening.
		longBaseQty := contractsToBaseQty(longPos.Contracts, longContractSize)
		shortBaseQty := contractsToBaseQty(shortPos.Contracts, shortContractSize)
		if !longBaseQty.Equal(shortBaseQty) {
			logger.Warn("reconcile: mismatched base qty on stuck opening, normalizing short leg",
				"long_base_qty", longBaseQty,
				"short_base_qty", shortBaseQty,
			)
			// The reopening is approved before the short is closed, so that a
			// refusal leaves the short as it is rather than gone.
			p.ShortContractSize = shortContractSize
			reopen := &resizeLeg{name: "short", contracts: baseQtyToContracts(longBaseQty, shortContractSize)}
			approved, err := t.guard.Approve(ctx, t.increaseRequest(p, reopen))
			if err != nil {
				// The position is still completed below, with what the venues
				// hold, so that it can be closed.
				t.recordRefusal(ctx, p, "normalizing the unequal short leg", err, nil,
					orderIntent(p, "short", "close", shortPos.Contracts),
					orderIntent(p, "short", "open", reopen.contracts))
			} else {
				// A short that is still there is not sold again on top of.
				if _, err := t.unwind(approved, p, "short", shortExch, shortPos.Contracts, shortPos.EntryPrice); err != nil {
					logger.Error("reconcile: short leg not closed, not reopening it", "error", err)
					p.ErrorMessage = fmt.Sprintf("reconcile opening: the legs are unequal, the short leg was not closed to be reopened: %v", err)
				} else {
					t.shortReopenToBase(approved, p, shortExch, longBaseQty, shortContractSize, logger)
				}
				if refetched, err := shortExch.FetchPosition(ctx, p.Symbol); err == nil {
					if refetched == nil {
						refetched = &base.ExchangePosition{Symbol: p.Symbol}
					}
					shortPos = refetched
				}
			}
		}
		logger.Info("reconcile: both legs present on exchanges, completing opening",
			"long_contracts", longPos.Contracts,
			"short_contracts", shortPos.Contracts,
		)
		t.completeStuckOpening(ctx, p, longPos, shortPos, logger)

	case longHas:
		// Only long leg filled — rollback.
		logger.Warn("reconcile: only long leg present, rolling back",
			"long_contracts", longPos.Contracts)
		p.LongContractSize = longContractSize
		if !t.allowRollback(ctx, p, "long", longPos.Contracts) {
			return
		}
		t.rollbackLoneLeg(ctx, p, "long", longExch, longPos)

	case shortHas:
		// Only short leg filled — rollback.
		logger.Warn("reconcile: only short leg present, rolling back",
			"short_contracts", shortPos.Contracts)
		p.ShortContractSize = shortContractSize
		if !t.allowRollback(ctx, p, "short", shortPos.Contracts) {
			return
		}
		t.rollbackLoneLeg(ctx, p, "short", shortExch, shortPos)

	default:
		// Neither leg has a position — mark as failed.
		logger.Info("reconcile: no legs found on exchanges, marking as failed")
		t.failPosition(ctx, p, fmt.Errorf("reconcile opening: no legs found after timeout"))
	}
}

// completeStuckOpening transitions a stuck "opening" position to "open" using
// the actual exchange state. Entry prices and quantities come from the exchange
// since the original order records may be incomplete.
func (t *Trader) completeStuckOpening(
	ctx context.Context,
	p *domain.Position,
	longPos, shortPos *base.ExchangePosition,
	logger *slog.Logger,
) {
	now := time.Now().UTC()
	p.Status = domain.PositionStatusOpen
	if !longPos.Contracts.IsPositive() || !shortPos.Contracts.IsPositive() {
		p.Status = domain.PositionStatusPartiallyOpen
	}
	p.OpenedAt = &now
	p.LongContractSize, _ = t.contractSizeFor(ctx, p.LongExchangeID, p.Symbol)
	p.ShortContractSize, _ = t.contractSizeFor(ctx, p.ShortExchangeID, p.Symbol)
	p.LongFilledQty = longPos.Contracts
	p.LongFilledBaseQty = contractsToBaseQty(longPos.Contracts, p.LongContractSize)
	p.LongEntryPrice = longPos.EntryPrice
	t.applyPositionEvent(p, readEvent(p.LongExchangeID, p.Symbol, longPos, p.LongContractSize), "long")
	p.ShortFilledQty = shortPos.Contracts
	p.ShortFilledBaseQty = contractsToBaseQty(shortPos.Contracts, p.ShortContractSize)
	p.ShortEntryPrice = shortPos.EntryPrice
	t.applyPositionEvent(p, readEvent(p.ShortExchangeID, p.Symbol, shortPos, p.ShortContractSize), "short")

	opened := t.event(ctx, p, domain.EventOpened,
		domain.OpenedEvent{Status: p.Status, StepsCompleted: p.StepsCompleted})
	if err := t.store.UpdatePosition(ctx, p, opened); err != nil {
		logger.Error("reconcile: update position to open", "error", err)
		return
	}

	logger.Info("reconcile: stuck opening position completed",
		"long_contracts", p.LongFilledQty,
		"short_contracts", p.ShortFilledQty,
		"long_base_qty", p.LongFilledBaseQty,
		"short_base_qty", p.ShortFilledBaseQty,
	)

	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
}

// allowRollback asks the guard before a lone leg is unwound. Refused, the
// position stays "opening", for the next start to try again: the venue still
// holds the leg.
func (t *Trader) allowRollback(ctx context.Context, p *domain.Position, leg string, contracts decimal.Decimal) bool {
	err := t.guard.AllowReduce(ctx)
	if err == nil {
		return true
	}
	t.recordRefusal(ctx, p, fmt.Sprintf("rollback of the lone %s leg (close it at the venue, or restart once it is allowed)", leg),
		err, nil, orderIntent(p, leg, "close", contracts))
	return false
}

// rollbackLoneLeg closes the one leg that a stuck opening filled and fails the
// position. A leg that is not closed stays on it instead, to be closed again.
func (t *Trader) rollbackLoneLeg(
	ctx context.Context,
	p *domain.Position,
	leg string,
	exch base.PrivateExchange,
	pos *base.ExchangePosition,
) {
	left, err := t.unwind(ctx, p, leg, exch, pos.Contracts, pos.EntryPrice)
	if err == nil {
		_ = t.failPosition(ctx, p, fmt.Errorf("reconcile opening: only %s leg filled, rolled back", leg),
			t.rollbackEvent(ctx, p, leg, domain.RollbackClosed, nil))
		return
	}
	t.logger.Error("reconcile: rollback order failed", "position_id", p.ID, "exchange", exch.ID(), "error", err)
	// What the venue holds replaces what a stepped open had counted so far.
	emptyOut(p, "long")
	emptyOut(p, "short")
	_ = t.keepHeld(ctx, p, []legFill{heldFill(p, leg, left, pos.EntryPrice, decimal.Zero)},
		fmt.Errorf("reconcile opening: only %s leg filled: %w", leg, err),
		t.rollbackEvent(ctx, p, leg, domain.RollbackHeld, err))
}

// shortReopenToBase sells the short leg again at the long leg's size. The order
// is stored before it is sent, with its client order ID (issue #67), and holds
// the venue's order ID after, so that its fills are collected (issue #69). An
// order that cannot be recorded is not sent.
func (t *Trader) shortReopenToBase(
	ctx context.Context,
	p *domain.Position,
	exch base.PrivateExchange,
	baseQty decimal.Decimal,
	contractSize decimal.Decimal,
	logger *slog.Logger,
) {
	contracts := baseQtyToContracts(baseQty, contractSize)
	if contracts.LessThanOrEqual(decimal.Zero) {
		return
	}
	rec := orderIntent(p, "short", "open", contracts)
	if _, err := t.sendRecorded(ctx, exch, &rec, false); err != nil {
		logger.Warn("reconcile: normalize reopen short failed", "exchange", exch.ID(), "error", err)
		t.appendEvents(ctx, t.unknownOrders(ctx, p, sentOrder{&rec, err})...)
	}
}

// ---------------------------------------------------------------------------
// Phase 3: recover stuck "closing" positions
// ---------------------------------------------------------------------------

// recoverStuckClosing finds positions stuck in "closing" status and re-runs
// the close flow. executeClose is idempotent — it handles legs that are
// already closed on the exchange via ErrPositionAlreadyClosed.
func (t *Trader) recoverStuckClosing(ctx context.Context) error {
	ctx = orderguard.WithPath(ctx, orderguard.PathReconcile)
	positions, err := t.store.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{domain.PositionStatusClosing},
	})
	if err != nil {
		return fmt.Errorf("list closing positions: %w", err)
	}

	if len(positions) == 0 {
		return nil
	}

	t.logger.Info("reconcile: retrying stuck closing positions", "count", len(positions))

	for i := range positions {
		p := &positions[i]
		logger := t.logger.With("position_id", p.ID, "symbol", p.Symbol)
		logger.Warn("reconcile: retrying stuck close")

		if err := t.executeClose(ctx, p.UserID, p.ID); err != nil {
			t.logUnfinished(ctx, "reconcile: retry close failed", p.ID, err)
		}
	}

	return nil
}
