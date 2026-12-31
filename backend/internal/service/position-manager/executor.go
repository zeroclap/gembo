package positionmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// runExecutor subscribes to Redis Pub/Sub for position open and close signals.
// When a position ID arrives on the pending channel, it executes the open flow.
// When a position ID arrives on the closing channel, it executes the close flow.
func (t *Trader) runExecutor(ctx context.Context) error {
	pubsub := t.redis.PSubscribe(ctx,
		rediskey.UserPositionPendingPattern(),
		rediskey.UserPositionClosingPattern(),
		rediskey.UserPositionResizePattern(),
	)
	defer pubsub.Close()

	// The api counts this channel's subscribers to say whether requests are being
	// taken. It follows the patterns above on the same connection, and it is a
	// channel and not a pattern because Redis counts a channel's subscribers only.
	if err := pubsub.Subscribe(ctx, rediskey.PositionManagerListening()); err != nil {
		// go-redis subscribes it again once it has reconnected.
		t.logger.Warn("subscribe the listening channel", "error", err)
	}

	ch := pubsub.Channel()
	t.rootCtx = ctx

	for {
		// A close for liquidation risk waits behind nothing that has not started.
		t.closeUrgent()
		select {
		case <-ctx.Done():
			return ctx.Err()

		case u := <-t.urgent:
			t.executeMarginClose(ctx, u)

		case d := <-t.armedReady():
			if !t.enterAfterRequests(ctx, ch, d) {
				return nil
			}

		case s := <-t.workReady():
			if !t.afterRequests(ctx, ch, func() { t.runWork(ctx, s) }) {
				return nil
			}

		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			t.handleSignal(ctx, msg)
		}
	}
}

// enterAfterRequests carries out the requests that are waiting on ch, and then
// enters the armed deal d.
func (t *Trader) enterAfterRequests(ctx context.Context, ch <-chan *goredis.Message, d domain.Deal) bool {
	return t.afterRequests(ctx, ch, func() { t.enterArmed(ctx, d) })
}

// afterRequests carries out the requests that are waiting on ch, and then then:
// no close waits behind an order that nobody asked for. It reports false when ch
// is closed.
func (t *Trader) afterRequests(ctx context.Context, ch <-chan *goredis.Message, then func()) bool {
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return false
			}
			t.handleSignal(ctx, msg)
		default:
			t.closeUrgent()
			then()
			return true
		}
	}
}

// handleSignal carries out one request of the API.
func (t *Trader) handleSignal(ctx context.Context, msg *goredis.Message) {
	positionID := msg.Payload
	userID := rediskey.UserIDFromChannel(msg.Channel)
	if userID == "" {
		t.logger.Warn("received position signal with invalid channel", "channel", msg.Channel)
		return
	}

	switch msg.Channel {
	case rediskey.UserPositionPending(userID):
		t.logger.Info("received open signal", "position_id", positionID)
		if err := t.executeOpen(ctx, userID, positionID); err != nil {
			t.logUnfinished(ctx, "execute open failed", positionID, err)
		}

	case rediskey.UserPositionClosing(userID):
		t.logger.Info("received close signal", "position_id", positionID)
		if err := t.executeClose(ctx, userID, positionID); err != nil {
			t.logUnfinished(ctx, "execute close failed", positionID, err)
		}

	case rediskey.UserPositionResize(userID):
		var sig domain.PositionSizeSignal
		if err := json.Unmarshal([]byte(msg.Payload), &sig); err != nil {
			t.logger.Warn("received invalid size signal", "error", err)
			return
		}
		t.logger.Info("received size signal", "position_id", sig.PositionID,
			"action", sig.Action, "delta_base_qty", sig.DeltaBaseQty)
		if err := t.executeResize(ctx, userID, sig); err != nil {
			t.logUnfinished(ctx, "execute size change failed", sig.PositionID, err)
		}

	}
}

// executeOpen opens a position that the API stored and asked for.
func (t *Trader) executeOpen(ctx context.Context, userID, positionID string) error {
	return t.runOpen(orderguard.WithPath(ctx, orderguard.PathOperator), userID, positionID, nil)
}

// runOpen handles the full open flow for a position, on the order path ctx
// names. gate, when not nil, is asked before each portion of a stepped open.
//  1. Fetch position from PG and validate status
//  2. Size the legs, check the venues' limits and ask the order guard
//  3. Set margin mode (with leverage) on both exchanges
//  4. Place market orders on both legs concurrently
//  5. Poll orders until filled
//  6. Update position with fill details and transition to "open"
func (t *Trader) runOpen(ctx context.Context, userID, positionID string, gate openGate) error {
	p, err := t.store.GetPosition(ctx, userID, positionID)
	if err != nil {
		return fmt.Errorf("get position: %w", err)
	}
	if p == nil {
		return fmt.Errorf("position %s not found", positionID)
	}
	if p.Status != domain.PositionStatusPending {
		t.logger.Warn("position not pending, skipping open",
			"position_id", positionID, "status", p.Status)
		return nil
	}

	// Transition to opening.
	p.Status = domain.PositionStatusOpening
	opening := t.event(ctx, p, domain.EventOpening, domain.OpeningEvent{StepsTotal: p.StepsTotal})
	if err := t.store.UpdatePosition(ctx, p, opening); err != nil {
		return fmt.Errorf("update position to opening: %w", err)
	}

	// Stepped execution: delegate to the stepped executor if configured.
	if isStepped(p) {
		return t.executeSteppedOpen(ctx, p, gate)
	}

	longExch, err := t.tradingExchangeForLeg(ctx, p, "long")
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("long exchange: %w", err))
	}
	shortExch, err := t.tradingExchangeForLeg(ctx, p, "short")
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("short exchange: %w", err))
	}

	longContractSize, shortContractSize, err := t.resolveLegContractSizes(ctx, p)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("resolve contract sizes: %w", err))
	}
	p.LongContractSize = longContractSize
	p.ShortContractSize = shortContractSize

	baseQty, err := t.resolveBaseQuantity(ctx, p, longExch, shortExch)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("resolve base quantity: %w", err))
	}

	// Refuse a size either venue would not take, before any order (issue #48). A
	// size in money is floored to a whole number of steps on both venues first, so
	// that both legs are opened for the same quantity.
	limits, err := t.loadOrderLimits(ctx, p, longContractSize, shortContractSize)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("load order limits: %w", err))
	}
	baseQty = ordersize.FloorToStep(baseQty, limits.floorTo(p))
	if err := t.checkOrders(ctx, p, limits, baseQty); err != nil {
		return t.failPosition(ctx, p, err, t.notSent(ctx, p, "open", domain.RuleOrderLimits, err))
	}
	p.RequestedBaseQty = baseQty

	longContracts := baseQtyToContracts(baseQty, longContractSize)
	shortContracts := baseQtyToContracts(baseQty, shortContractSize)
	if longContracts.LessThanOrEqual(decimal.Zero) || shortContracts.LessThanOrEqual(decimal.Zero) {
		return t.failPosition(ctx, p, fmt.Errorf("resolved non-positive contracts: long=%s short=%s", longContracts, shortContracts))
	}

	// With a max impact, both books are read for the size of these orders right
	// before they are sent (issue #177).
	books, err := t.checkMaxImpact(ctx, p, baseQty, decimal.Zero, decimal.Zero)
	if err != nil {
		p.StopReason = domain.StopReasonDepth
		return t.failPosition(ctx, p, err, t.notSent(ctx, p, "open", domain.RuleDepth, err))
	}

	// The guard decides both legs, and their margin settings, before anything is
	// sent to either venue.
	ctx, err = t.approveOpen(ctx, p, true, baseQty)
	if err != nil {
		return t.refuseOpen(ctx, p, err, baseQty)
	}

	// Configure leverage and margin mode on both exchanges.
	// Use per-position leverage when set, falling back to global config.
	leverage := t.resolveLeverage(p)
	if err := t.configureExchangeWithLeverage(ctx, longExch, p.Symbol, leverage); err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("configure long exchange: %w", err))
	}
	if err := t.configureExchangeWithLeverage(ctx, shortExch, p.Symbol, leverage); err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("configure short exchange: %w", err))
	}

	if err := t.store.UpdatePosition(ctx, p); err != nil {
		return fmt.Errorf("persist sizing fields: %w", err)
	}

	// Create order records in PG before submitting to exchanges.
	longOrder := orderIntent(p, "long", "open", longContracts)
	shortOrder := orderIntent(p, "short", "open", shortContracts)
	books.predict(&longOrder, &shortOrder)

	// Stored with their client order IDs before either is sent (issue #67).
	if err := t.storeOrder(ctx, &longOrder); err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("create long order record: %w", err))
	}
	if err := t.storeOrder(ctx, &shortOrder); err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("create short order record: %w", err))
	}

	// Place both orders concurrently.
	// IMPORTANT: we do NOT use errgroup.WithContext here because one leg
	// failing must not cancel the other's context. If leg A fails instantly
	// (e.g. InvalidOrder) but leg B already submitted an order to the exchange,
	// cancelling B's context would prevent us from capturing its result — leaving
	// an orphaned position on the exchange with no rollback.
	type orderResult struct {
		order *domain.ExchangeOrder
		err   error
	}

	var longRes, shortRes orderResult

	var g errgroup.Group

	g.Go(func() error {
		filled, err := t.placeAndPoll(
			ctx,
			longExch,
			p.Symbol,
			domain.OrderSideBuy,
			longContracts,
			baseQty,
			longContractSize,
			&longOrder,
		)
		longRes = orderResult{order: filled, err: err}
		// Always return nil — we handle errors ourselves after both goroutines finish.
		return nil
	})

	g.Go(func() error {
		filled, err := t.placeAndPoll(
			ctx,
			shortExch,
			p.Symbol,
			domain.OrderSideSell,
			shortContracts,
			baseQty,
			shortContractSize,
			&shortOrder,
		)
		shortRes = orderResult{order: filled, err: err}
		return nil
	})

	_ = g.Wait() // both goroutines always return nil

	if longRes.err != nil || shortRes.err != nil {
		err := buildLegError(longRes.err, shortRes.err)
		// An order that may exist is neither rolled back around nor failed on: the
		// other leg may be its pair (issue #67).
		if isUnknown(longRes.err) || isUnknown(shortRes.err) {
			return t.holdUnknown(ctx, p, "open", err, t.unknownOrders(ctx, p,
				sentOrder{&longOrder, longRes.err}, sentOrder{&shortOrder, shortRes.err})...)
		}
		left, undone, undoErr := t.attemptRollback(ctx, p,
			&openLeg{exch: longExch, order: &longOrder}, &openLeg{exch: shortExch, order: &shortOrder})
		events := append([]domain.DealEvent{t.stepEvent(ctx, p, 1, failedOutcome(&longOrder, &shortOrder),
			domain.StopReasonStepFailed, &longOrder, &shortOrder)}, undone...)
		if len(left) > 0 {
			return t.keepHeld(ctx, p, left, inOneLine(err, undoErr), events...)
		}
		return t.failPosition(ctx, p, err, events...)
	}

	longResult, shortResult := longRes.order, shortRes.order

	// Both legs filled — update position with fill details.
	now := time.Now().UTC()
	p.Status = domain.PositionStatusOpen
	p.OpenedAt = &now
	p.LongEntryPrice = longResult.AveragePrice
	p.LongFilledQty = longResult.FilledQty
	p.LongFilledBaseQty = contractsToBaseQty(longResult.FilledQty, p.LongContractSize)
	p.LongEntryCost = longResult.Cost
	p.LongEntryFees = longResult.FeeCost
	p.ShortEntryPrice = shortResult.AveragePrice
	p.ShortFilledQty = shortResult.FilledQty
	p.ShortFilledBaseQty = contractsToBaseQty(shortResult.FilledQty, p.ShortContractSize)
	p.ShortEntryCost = shortResult.Cost
	p.ShortEntryFees = shortResult.FeeCost
	books.recordExit(p)

	if err := t.store.UpdatePosition(ctx, p,
		t.stepEvent(ctx, p, 1, domain.StepFilled, domain.StopReasonNone, &longOrder, &shortOrder),
		t.event(ctx, p, domain.EventOpened, domain.OpenedEvent{Status: p.Status}),
	); err != nil {
		return fmt.Errorf("update position to open: %w", err)
	}

	t.logger.Info("position opened",
		"position_id", p.ID,
		"symbol", p.Symbol,
		"long_price", p.LongEntryPrice,
		"short_price", p.ShortEntryPrice,
		"long_qty", p.LongFilledQty,
		"short_qty", p.ShortFilledQty,
	)

	// Notify position update via Redis Pub/Sub.
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	t.noteSpreadPosition(p)

	return nil
}

// executeClose handles the full close flow for a position:
//  1. Fetch position and validate status
//  2. Ask the order guard; refused, the position goes back to open
//  3. Place close orders concurrently on the legs it still holds
//  4. Update position with exit details and transition to "closed"
//
// A close that does not complete never fails the position (see keepOpen).
func (t *Trader) executeClose(ctx context.Context, userID, positionID string) error {
	p, err := t.store.GetPosition(ctx, userID, positionID)
	if err != nil {
		return fmt.Errorf("get position: %w", err)
	}
	if p == nil {
		return fmt.Errorf("position %s not found", positionID)
	}
	if p.Status != domain.PositionStatusClosing {
		t.logger.Warn("position not closing, skipping",
			"position_id", positionID, "status", p.Status)
		return nil
	}

	// A close the guard refuses is not a venue's failure: the position is still
	// open, and both legs are decided together.
	ctx = orderguard.WithPath(ctx, closePath(p.CloseReason))
	if err := t.guard.AllowReduce(ctx); err != nil {
		return t.refuseClose(ctx, p, err)
	}

	long, short := &closeLeg{name: "long"}, &closeLeg{name: "short"}
	legs := []*closeLeg{long, short}
	for _, l := range legs {
		if !legContracts(p, l.name).IsPositive() {
			l.err = t.emptyLeg(ctx, p, l.name) // the other leg is still closed
			continue
		}
		if l.exch, err = t.tradingExchangeForLeg(ctx, p, l.name); err != nil {
			return t.keepOpen(ctx, p, fmt.Errorf("%s exchange: %w", l.name, err))
		}
		l.record = orderIntent(p, l.name, "close", legContracts(p, l.name))
	}
	for _, l := range legs {
		if l.exch == nil {
			continue
		}
		// Stored with its client order ID before it is sent (issue #67).
		if err := t.storeOrder(ctx, &l.record); err != nil {
			return t.keepOpen(ctx, p, fmt.Errorf("create %s close order record: %w", l.name, err))
		}
	}

	// Place close orders concurrently. One leg's failure must not cancel the
	// other: what each order did decides what the position still holds.
	var g errgroup.Group
	for _, l := range legs {
		if l.exch == nil {
			continue
		}
		g.Go(func() error {
			t.sendClose(ctx, p, l)
			return nil
		})
	}
	_ = g.Wait() // each leg keeps its own error

	// Count what filled even when the other leg failed. A leg that was already
	// closed at the venue has no price here.
	for _, l := range legs {
		switch {
		case l.exch == nil: // nothing was sent
		case l.fill != nil:
			t.recordRealized(ctx, p, l.name, legEntryPrice(p, l.name), l.fill)
			recordExit(p, l.name, l.fill)
		case l.record.FilledQty.IsPositive(): // filled in part, then failed
			t.recordRealized(ctx, p, l.name, legEntryPrice(p, l.name), &l.record)
		}
	}
	if long.err != nil || short.err != nil {
		for _, l := range legs {
			takeOffFilled(p, l)
		}
		err := buildLegError(long.err, short.err)
		// A leg whose order may exist is not failed, and the position is not put
		// back to be closed again: it stays closing, and the next start asks the
		// venue (issue #67). takeOffFilled has left that leg as it was.
		if isUnknown(long.err) || isUnknown(short.err) {
			return t.holdUnknown(ctx, p, "close", err, t.unknownOrders(ctx, p,
				sentOrder{&long.record, long.err}, sentOrder{&short.record, short.err})...)
		}
		return t.keepOpen(ctx, p, err)
	}

	// Update position with exit details.
	now := time.Now().UTC()
	p.Status = domain.PositionStatusClosed
	p.ClosedAt = &now
	// The spread monitor marks a position with why it is closing it, which stays.
	// Any other close that gets here was asked for through the API.
	// So does a work order's.
	if closePath(p.CloseReason) == orderguard.PathOperator {
		p.CloseReason = domain.CloseReasonNormal
	}
	clearCloseFailure(p)
	clearGuardNote(p)

	// Compute final funding P&L.
	fundingPnL, err := t.store.SumFundingPnL(ctx, p.UserID, p.ID)
	if err != nil {
		t.logger.Warn("sum funding pnl on close", "error", err)
	} else {
		p.TotalFundingPnL = fundingPnL
	}

	if err := t.store.UpdatePosition(ctx, p, t.closedEvent(ctx, p, t.exitSummary(ctx, long, short))); err != nil {
		return fmt.Errorf("update position to closed: %w", err)
	}

	t.logger.Info("position closed",
		"position_id", p.ID,
		"symbol", p.Symbol,
		"long_exit_price", p.LongExitPrice,
		"short_exit_price", p.ShortExitPrice,
		"total_funding_pnl", p.TotalFundingPnL,
	)

	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	t.noteSpreadPosition(p)

	return nil
}

// configureExchange sets margin mode (with optional leverage) on an exchange for a symbol.
// Deprecated: use configureExchangeWithLeverage for per-position leverage support.
func (t *Trader) configureExchange(ctx context.Context, exch base.PrivateExchange, symbol string) error {
	return t.configureExchangeWithLeverage(ctx, exch, symbol, t.cfg.Leverage)
}

// resolveLeverage returns the per-position leverage if set, otherwise falls back
// to the global TraderConfig.Leverage.
func (t *Trader) resolveLeverage(p *domain.Position) int {
	if p.Leverage > 0 {
		return p.Leverage
	}
	return t.cfg.Leverage
}

// placeAndPoll places a market order and polls until it reaches a terminal state.
// It updates the order record in PG as the order progresses.
func (t *Trader) placeAndPoll(
	ctx context.Context,
	exch base.PrivateExchange,
	symbol string,
	side domain.OrderSide,
	contracts decimal.Decimal,
	requestedBaseQty decimal.Decimal,
	contractSize decimal.Decimal,
	orderRec *domain.ExchangeOrder,
) (*domain.ExchangeOrder, error) {
	amount := contracts.InexactFloat64()
	logger := t.logger.With(
		"exchange", exch.ID(),
		"symbol", symbol,
		"side", side,
		"amount", amount,
	)

	logger.Info("placing market order", "client_order_id", orderRec.ClientOrderID)
	done := t.logWorkOrder(ctx, orderRec, contracts, requestedBaseQty, false)
	result, err := t.sendOrder(ctx, exch, orderRec, symbol, side, amount, false)
	if err != nil {
		done(err)
		return nil, fmt.Errorf("create market order: %w", err)
	}

	filled, err := t.pollOrder(ctx, exch, symbol, result, orderRec, logger, contracts, requestedBaseQty, contractSize)
	done(err)
	return filled, err
}

// closeAndPoll places a reduce-only market order and polls until it reaches a
// terminal state. It updates the order record in PG as the order progresses.
func (t *Trader) closeAndPoll(
	ctx context.Context,
	exch base.PrivateExchange,
	symbol string,
	side domain.OrderSide,
	contracts decimal.Decimal,
	requestedBaseQty decimal.Decimal,
	contractSize decimal.Decimal,
	orderRec *domain.ExchangeOrder,
) (*domain.ExchangeOrder, error) {
	amount := contracts.InexactFloat64()
	logger := t.logger.With(
		"exchange", exch.ID(),
		"symbol", symbol,
		"side", side,
		"amount", amount,
	)

	logger.Info("placing close market order", "client_order_id", orderRec.ClientOrderID)
	done := t.logWorkOrder(ctx, orderRec, contracts, requestedBaseQty, true)
	result, err := t.sendOrder(ctx, exch, orderRec, symbol, side, amount, true)
	if err != nil {
		done(err)
		return nil, fmt.Errorf("close market order: %w", err)
	}

	filled, err := t.pollOrder(ctx, exch, symbol, result, orderRec, logger, contracts, requestedBaseQty, contractSize)
	done(err)
	return filled, err
}

// How often and how many times a sent order is polled: 30 seconds in all.
// Variables so that a test of an order that never ends does not wait for it.
var (
	pollInterval = 500 * time.Millisecond
	maxPolls     = 60
)

// pollOrder polls an exchange order until it reaches a terminal state.
func (t *Trader) pollOrder(
	ctx context.Context,
	exch base.PrivateExchange,
	symbol string,
	result *domain.ExchangeOrder,
	orderRec *domain.ExchangeOrder,
	logger *slog.Logger,
	contracts decimal.Decimal,
	requestedBaseQty decimal.Decimal,
	contractSize decimal.Decimal,
) (*domain.ExchangeOrder, error) {
	// Update order record with exchange ID.
	orderRec.ExchangeOrderID = result.ExchangeOrderID
	orderRec.Status = "submitted"
	orderRec.RequestedQty = contracts
	orderRec.RequestedBaseQty = requestedBaseQty
	orderRec.ContractSize = contractSize
	t.saveOrder(ctx, orderRec)

	// Poll order status until terminal.
	for i := range maxPolls {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}

		fetched, err := exch.FetchOrder(ctx, result.ExchangeOrderID, symbol)
		if err != nil {
			logger.Warn("poll order failed, retrying", "attempt", i+1, "error", err)
			continue
		}

		logger.Debug("order status", "status", fetched.Status, "filled", fetched.FilledQty)

		// Update order record.
		orderRec.FilledQty = fetched.FilledQty
		orderRec.FilledBaseQty = contractsToBaseQty(fetched.FilledQty, contractSize)
		orderRec.AveragePrice = fetched.AveragePrice
		orderRec.Cost = fetched.Cost
		orderRec.FeeCost = fetched.FeeCost
		orderRec.Status = fetched.Status
		orderRec.RawResponse = fetched.RawResponse
		t.saveOrder(ctx, orderRec)

		switch fetched.Status {
		case "closed": // CCXT uses "closed" for filled
			logger.Info("order filled",
				"filled_qty", fetched.FilledQty,
				"avg_price", fetched.AveragePrice,
				"fee", fetched.FeeCost,
			)
			return fetched, nil
		case "canceled", "cancelled", "expired", "rejected":
			return nil, fmt.Errorf("order %s on %s: %s", fetched.ExchangeOrderID, exch.ID(), fetched.Status)
		}
		// "open" — keep polling.
	}

	return nil, fmt.Errorf("order %s on %s did not fill within timeout", result.ExchangeOrderID, exch.ID())
}

// buildLegError combines long and short leg errors into a single error.
func buildLegError(longErr, shortErr error) error {
	switch {
	case longErr != nil && shortErr != nil:
		return fmt.Errorf("both legs failed: long: %w; short: %v", longErr, shortErr)
	case longErr != nil:
		return fmt.Errorf("long leg: %w", longErr)
	default:
		return fmt.Errorf("short leg: %w", shortErr)
	}
}

// closedEvent is the end of a position that was just closed. work is what a
// work order's exit had filled, when its own close ended the position.
func (t *Trader) closedEvent(ctx context.Context, p *domain.Position, work *domain.WorkSummary) domain.DealEvent {
	return t.event(ctx, p, domain.EventClosed, domain.ClosedEvent{
		CloseReason: p.CloseReason, TotalFundingPnL: p.TotalFundingPnL, Work: work,
	})
}

// failPosition marks a position as failed with the given error message. events
// say what led to it, and are recorded before the failure itself.
func (t *Trader) failPosition(ctx context.Context, p *domain.Position, cause error, events ...domain.DealEvent) error {
	p.Status = domain.PositionStatusFailed
	p.ErrorMessage = cause.Error()
	events = append(events, t.event(ctx, p, domain.EventFailed, domain.ErrorEvent{Error: cause.Error()}))
	if err := t.store.UpdatePosition(ctx, p, events...); err != nil {
		t.logger.Error("failed to update position to failed state",
			"position_id", p.ID, "error", err)
	}
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	return cause
}
