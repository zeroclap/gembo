package positionmanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// isStepped returns true if the position should use stepped execution.
func isStepped(p *domain.Position) bool {
	return p.PortionSize.GreaterThan(decimal.Zero) && p.StepsTotal > 1
}

// executeSteppedOpen handles the full open flow for a stepped position:
//  1. Validate and transition to "opening"
//  2. Optionally check margin capital availability
//  3. Size and check every portion, check the first against the max impact, ask
//     the order guard for the whole plan, then configure leverage on both
//     exchanges
//  4. Loop over each step:
//     a. Check the portion against both venues' order limits (issue #48)
//     b. Check price range against live tickers, and, for an armed entry, that
//     its feed is current and its offer still meets the deal (issue #216)
//     c. With a max impact, read both books and check the portion (issue #177)
//     d. Ask the order guard again: the kill switch or a price may have changed
//     e. Place one portion on both legs concurrently
//     f. Accumulate fill data (VWAP entry price, total qty, cost, fees)
//     g. Persist progress after each step
//  5. Finalize: mark as "open" (all steps) or "partially_open" (stopped early)
func (t *Trader) executeSteppedOpen(ctx context.Context, p *domain.Position, gate openGate) error {
	longExch, err := t.tradingExchangeForLeg(ctx, p, "long")
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("long exchange: %w", err))
	}
	shortExch, err := t.tradingExchangeForLeg(ctx, p, "short")
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("short exchange: %w", err))
	}

	// Optional margin capital check before starting.
	if p.MarginCapital.GreaterThan(decimal.Zero) {
		if err := t.checkMarginCapital(ctx, longExch, shortExch, p); err != nil {
			return t.failPosition(ctx, p, fmt.Errorf("margin capital check: %w", err))
		}
	}

	longContractSize, shortContractSize, err := t.resolveLegContractSizes(ctx, p)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("resolve contract sizes: %w", err))
	}
	p.LongContractSize = longContractSize
	p.ShortContractSize = shortContractSize

	totalBaseQty, err := t.resolveBaseQuantity(ctx, p, longExch, shortExch)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("resolve base quantity: %w", err))
	}
	p.RequestedBaseQty = totalBaseQty

	if err := t.store.UpdatePosition(ctx, p); err != nil {
		return fmt.Errorf("persist sizing fields: %w", err)
	}

	// Resolve per-step amount in base currency.
	portionBaseQty, err := t.resolvePortionBaseQty(ctx, p, longExch, shortExch)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("resolve portion base quantity: %w", err))
	}

	// Refuse a size either venue would not take before the first order, not after
	// earlier portions have filled: every portion, the last included, is planned
	// and checked now. Each is checked again just before it is sent.
	limits, err := t.loadOrderLimits(ctx, p, longContractSize, shortContractSize)
	if err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("load order limits: %w", err))
	}
	floorTo := limits.floorTo(p)
	plan := ordersize.Plan(totalBaseQty, portionBaseQty, p.StepsTotal, floorTo)
	if err := t.checkOrders(ctx, p, limits, plan...); err != nil {
		return t.failPosition(ctx, p, err, t.notSent(ctx, p, "open", domain.RuleOrderLimits, err))
	}

	// With a max impact, the first portion is checked before anything at all is
	// sent, the margin settings included, as a single open is (issue #177). Each
	// portion, the first too, is checked again right before it is sent.
	if len(plan) > 0 {
		if _, err := t.checkMaxImpact(ctx, p, plan[0], decimal.Zero, decimal.Zero); err != nil {
			p.StopReason = domain.StopReasonDepth
			return t.failPosition(ctx, p, fmt.Errorf("step 1: %w", err), t.notSent(ctx, p, "step 1", domain.RuleDepth, err))
		}
	}

	// The guard decides the whole plan, and the margin settings, before anything
	// is sent to either venue.
	approved, err := t.approveOpen(ctx, p, true, plan...)
	if err != nil {
		return t.refuseOpen(ctx, p, err, plan...)
	}
	leverage := t.resolveLeverage(p)
	if err := t.configureExchangeWithLeverage(approved, longExch, p.Symbol, leverage); err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("configure long exchange: %w", err))
	}
	if err := t.configureExchangeWithLeverage(approved, shortExch, p.Symbol, leverage); err != nil {
		return t.failPosition(ctx, p, fmt.Errorf("configure short exchange: %w", err))
	}

	t.logger.Info("starting stepped execution",
		"position_id", p.ID,
		"symbol", p.Symbol,
		"steps_total", p.StepsTotal,
		"portion_base_qty", portionBaseQty,
		"order_base_qtys", plan,
	)

	// Accumulate fill data across steps for VWAP calculation.
	var (
		longTotalQty     decimal.Decimal
		longTotalBaseQty decimal.Decimal
		longTotalCost    decimal.Decimal
		longTotalFees    decimal.Decimal

		shortTotalQty     decimal.Decimal
		shortTotalBaseQty decimal.Decimal
		shortTotalCost    decimal.Decimal
		shortTotalFees    decimal.Decimal

		// Why the open stopped, when it stopped on an order that was not sent.
		// stopErr is the order guard's refusal, the price range or the max impact.
		limitErr, stopErr error
		// Set when a step's order may exist and the venue could not be asked
		// (issue #67): nothing is rolled back or finalized on it.
		unknownErr error

		// What a step that failed left behind, and why.
		left    []legFill
		stepErr error
		// The events of the step that stopped the open, recorded with the
		// write that ends it.
		stopped []domain.DealEvent
	)
	// notSentStep is the events of a step that was not sent.
	notSentStep := func(n int, rule domain.NotSentRule, why error) []domain.DealEvent {
		return []domain.DealEvent{
			t.stepEvent(ctx, p, n, domain.StepStopped, p.StopReason, nil, nil),
			t.notSent(ctx, p, fmt.Sprintf("step %d", n), rule, why),
		}
	}

	for step := range p.StepsTotal {
		stepNum := step + 1
		// A pair about to lose a leg is closed before this open goes on.
		t.closeUrgent()

		// For the last step, clamp to remaining base quantity. Once all of it has
		// been sent there is nothing left to order, whatever the step count says.
		stepBaseQty := portionBaseQty
		remainingBaseQty := totalBaseQty.Sub(longTotalBaseQty)
		if !remainingBaseQty.IsPositive() {
			break
		}
		if remainingBaseQty.LessThan(stepBaseQty) {
			stepBaseQty = remainingBaseQty
		}
		// A size in money is floored to a whole number of steps on both venues.
		stepBaseQty = ordersize.FloorToStep(stepBaseQty, floorTo)

		// The portion goes out as it is or not at all (issue #48): the venues'
		// limits and prices may have moved since the position was created.
		if err := t.checkOrders(ctx, p, limits, stepBaseQty); err != nil {
			limitErr = err
			p.StopReason = domain.StopReasonOrderLimits
			stopped = notSentStep(stepNum, domain.RuleOrderLimits, err)
			t.logger.Warn("stepped execution stopped: order size outside venue limits",
				"position_id", p.ID,
				"step", stepNum,
				"base_qty", stepBaseQty,
				"error", err,
			)
			break
		}

		longStepContracts := baseQtyToContracts(stepBaseQty, longContractSize)
		shortStepContracts := baseQtyToContracts(stepBaseQty, shortContractSize)

		// Check price range from live tickers.
		if ok, reason := t.checkPriceRange(ctx, p); !ok {
			stopErr = fmt.Errorf("step %d not sent: %s", stepNum, reason)
			p.StopReason = domain.StopReasonPriceExceeded
			stopped = notSentStep(stepNum, domain.RulePriceExceeded, errors.New(reason))
			t.logger.Warn("stepped execution stopped: price out of range",
				"position_id", p.ID,
				"step", stepNum,
				"reason", reason,
			)
			break
		}

		// An armed entry is held to what it was entered on, portion by portion.
		if gate != nil {
			if rule, err := gate(ctx, p); err != nil {
				stopErr = fmt.Errorf("step %d not sent: %w", stepNum, err)
				p.StopReason = domain.StopReasonConditions
				stopped = notSentStep(stepNum, rule, err)
				t.logger.Warn("stepped execution stopped: the conditions of the armed entry",
					"position_id", p.ID,
					"step", stepNum,
					"error", err,
				)
				break
			}
		}

		// With a max impact, both books are read for the size of this portion
		// right before it is sent (issue #177).
		books, err := t.checkMaxImpact(ctx, p, stepBaseQty, longTotalBaseQty, shortTotalBaseQty)
		if err != nil {
			stopErr = fmt.Errorf("step %d: %w", stepNum, err)
			p.StopReason = domain.StopReasonDepth
			stopped = notSentStep(stepNum, domain.RuleDepth, err)
			t.logger.Warn("stepped execution stopped by the max impact",
				"position_id", p.ID,
				"step", stepNum,
				"error", err,
			)
			break
		}

		// Both legs of the portion are approved or neither is.
		stepCtx, err := t.approveOpen(ctx, p, false, stepBaseQty)
		if err != nil {
			stopErr = fmt.Errorf("step %d not sent: %w", stepNum, err)
			p.StopReason = domain.StopReasonOrderGuard
			stopped = notSentStep(stepNum, domain.RuleOrderGuard, err)
			t.logger.Warn("stepped execution stopped by the order guard",
				"position_id", p.ID,
				"step", stepNum,
				"error", err,
			)
			break
		}

		// Create order records for this step.
		longOrder := orderIntent(p, "long", "open", longStepContracts)
		shortOrder := orderIntent(p, "short", "open", shortStepContracts)
		books.predict(&longOrder, &shortOrder)

		if err := t.storeOrder(ctx, &longOrder); err != nil {
			p.StopReason = domain.StopReasonStepFailed
			stopped = []domain.DealEvent{t.stepEvent(ctx, p, stepNum, domain.StepStopped, p.StopReason, nil, nil)}
			t.logger.Error("stepped execution: create long order record", "position_id", p.ID, "step", stepNum, "error", err)
			break
		}
		if err := t.storeOrder(ctx, &shortOrder); err != nil {
			p.StopReason = domain.StopReasonStepFailed
			stopped = []domain.DealEvent{t.stepEvent(ctx, p, stepNum, domain.StepStopped, p.StopReason, &longOrder, nil)}
			t.logger.Error("stepped execution: create short order record", "position_id", p.ID, "step", stepNum, "error", err)
			break
		}

		// Place both legs concurrently for this step.
		type orderResult struct {
			order *domain.ExchangeOrder
			err   error
		}

		var longRes, shortRes orderResult
		var g errgroup.Group

		g.Go(func() error {
			filled, err := t.placeAndPoll(
				stepCtx,
				longExch,
				p.Symbol,
				domain.OrderSideBuy,
				longStepContracts,
				stepBaseQty,
				longContractSize,
				&longOrder,
			)
			longRes = orderResult{order: filled, err: err}
			return nil
		})

		g.Go(func() error {
			filled, err := t.placeAndPoll(
				stepCtx,
				shortExch,
				p.Symbol,
				domain.OrderSideSell,
				shortStepContracts,
				stepBaseQty,
				shortContractSize,
				&shortOrder,
			)
			shortRes = orderResult{order: filled, err: err}
			return nil
		})

		_ = g.Wait()

		if longRes.err != nil || shortRes.err != nil {
			// An order that may exist is not rolled back around: the other leg may be
			// its pair, and the position is left for the next start to look at.
			if isUnknown(longRes.err) || isUnknown(shortRes.err) {
				unknownErr = fmt.Errorf("step %d: %w", stepNum, buildLegError(longRes.err, shortRes.err))
				p.StopReason = domain.StopReasonStepFailed
				stopped = t.unknownOrders(ctx, p, sentOrder{&longOrder, longRes.err}, sentOrder{&shortOrder, shortRes.err})
				break
			}
			// Step failed. Rollback this step's fills if needed.
			var (
				undone  []domain.DealEvent
				undoErr error
			)
			left, undone, undoErr = t.attemptRollback(ctx, p,
				&openLeg{exch: longExch, order: &longOrder}, &openLeg{exch: shortExch, order: &shortOrder})
			stopped = append([]domain.DealEvent{t.stepEvent(ctx, p, stepNum, failedOutcome(&longOrder, &shortOrder),
				domain.StopReasonStepFailed, &longOrder, &shortOrder)}, undone...)
			stepErr = inOneLine(fmt.Errorf("step %d: %w", stepNum, buildLegError(longRes.err, shortRes.err)), undoErr)
			p.StopReason = domain.StopReasonStepFailed
			t.logger.Error("stepped execution: step failed",
				"position_id", p.ID,
				"step", stepNum,
				"long_err", longRes.err,
				"short_err", shortRes.err,
			)
			break
		}

		longFilled, shortFilled := longRes.order, shortRes.order

		// Accumulate fill data.
		longTotalQty = longTotalQty.Add(longFilled.FilledQty)
		longTotalBaseQty = longTotalBaseQty.Add(contractsToBaseQty(longFilled.FilledQty, longContractSize))
		longTotalCost = longTotalCost.Add(longFilled.Cost)
		longTotalFees = longTotalFees.Add(longFilled.FeeCost)

		shortTotalQty = shortTotalQty.Add(shortFilled.FilledQty)
		shortTotalBaseQty = shortTotalBaseQty.Add(contractsToBaseQty(shortFilled.FilledQty, shortContractSize))
		shortTotalCost = shortTotalCost.Add(shortFilled.Cost)
		shortTotalFees = shortTotalFees.Add(shortFilled.FeeCost)

		p.StepsCompleted = stepNum
		books.recordExit(p)

		// Update position with running totals after each step for durability.
		p.LongFilledQty = longTotalQty
		p.LongFilledBaseQty = longTotalBaseQty
		p.LongEntryCost = longTotalCost
		p.LongEntryFees = longTotalFees
		p.LongEntryPrice = vwapPrice(longTotalCost, longTotalBaseQty)

		p.ShortFilledQty = shortTotalQty
		p.ShortFilledBaseQty = shortTotalBaseQty
		p.ShortEntryCost = shortTotalCost
		p.ShortEntryFees = shortTotalFees
		p.ShortEntryPrice = vwapPrice(shortTotalCost, shortTotalBaseQty)

		done := t.stepEvent(ctx, p, stepNum, domain.StepFilled, domain.StopReasonNone, &longOrder, &shortOrder)
		if err := t.store.UpdatePosition(ctx, p, done); err != nil {
			t.logger.Error("stepped execution: persist step progress",
				"position_id", p.ID, "step", stepNum, "error", err)
			// Continue — the data is in memory even if the persist failed.
		}

		t.logger.Info("step completed",
			"position_id", p.ID,
			"step", stepNum,
			"steps_total", p.StepsTotal,
			"long_contracts", longTotalQty,
			"short_contracts", shortTotalQty,
			"long_base_qty", longTotalBaseQty,
			"short_base_qty", shortTotalBaseQty,
		)
	}

	if unknownErr != nil {
		return t.holdUnknown(ctx, p, "stepped open", unknownErr, stopped...)
	}

	// Finalize the position based on how many steps completed.
	if len(left) > 0 {
		return t.keepHeld(ctx, p, left, stepErr, stopped...)
	}
	if p.StepsCompleted == 0 {
		if limitErr != nil {
			return t.failPosition(ctx, p, limitErr, stopped...)
		}
		if stopErr != nil {
			return t.failPosition(ctx, p, stopErr, stopped...)
		}
		return t.failPosition(ctx, p, fmt.Errorf("stepped execution: no steps completed, stop_reason=%s", p.StopReason), stopped...)
	}

	now := time.Now().UTC()
	p.OpenedAt = &now
	if stopErr != nil {
		p.ErrorMessage = stopErr.Error()
	}

	if p.StepsCompleted == p.StepsTotal {
		p.Status = domain.PositionStatusOpen
	} else {
		// Partial fill — position is open but smaller than requested.
		p.Status = domain.PositionStatusOpen
	}

	events := append(stopped, t.event(ctx, p, domain.EventOpened,
		domain.OpenedEvent{Status: p.Status, StepsCompleted: p.StepsCompleted}))
	if err := t.store.UpdatePosition(ctx, p, events...); err != nil {
		return fmt.Errorf("update position to open: %w", err)
	}

	t.logger.Info("stepped position opened",
		"position_id", p.ID,
		"symbol", p.Symbol,
		"steps_completed", p.StepsCompleted,
		"steps_total", p.StepsTotal,
		"stop_reason", p.StopReason,
		"long_price", p.LongEntryPrice,
		"short_price", p.ShortEntryPrice,
		"long_contracts", p.LongFilledQty,
		"short_contracts", p.ShortFilledQty,
		"long_base_qty", p.LongFilledBaseQty,
		"short_base_qty", p.ShortFilledBaseQty,
	)

	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	return nil
}

// resolvePortionBaseQty determines the per-step order amount in base quantity.
func (t *Trader) resolvePortionBaseQty(
	ctx context.Context,
	p *domain.Position,
	longExch, shortExch base.PrivateExchange,
) (decimal.Decimal, error) {
	if p.SizeType == domain.SizeTypeQuantity {
		return p.PortionSize, nil
	}

	// SizeTypePrice — need a reference price to convert.
	refPrice, err := t.referencePrice(ctx, p.Symbol, longExch, shortExch)
	if err != nil {
		return decimal.Zero, err
	}
	if refPrice.LessThanOrEqual(decimal.Zero) {
		return decimal.Zero, fmt.Errorf("reference price must be positive")
	}

	return p.PortionSize.Div(refPrice), nil
}

// referencePrice fetches a mark price from one of the exchanges for USD→base conversion.
func (t *Trader) referencePrice(
	ctx context.Context,
	symbol string,
	longExch, shortExch base.PrivateExchange,
) (decimal.Decimal, error) {
	longPos, err := longExch.FetchPosition(ctx, symbol)
	if err == nil && longPos != nil && !longPos.MarkPrice.IsZero() {
		return longPos.MarkPrice, nil
	}

	shortPos, err := shortExch.FetchPosition(ctx, symbol)
	if err == nil && shortPos != nil && !shortPos.MarkPrice.IsZero() {
		return shortPos.MarkPrice, nil
	}

	// Fall back to the stored tickers.
	ticker, err := t.fetchTicker(ctx, longExch.ID(), symbol)
	if err == nil && !ticker.Price.IsZero() {
		return ticker.Price, nil
	}
	ticker, err = t.fetchTicker(ctx, shortExch.ID(), symbol)
	if err == nil && !ticker.Price.IsZero() {
		return ticker.Price, nil
	}

	return decimal.Zero, fmt.Errorf("unable to determine reference price for %s", symbol)
}

// checkPriceRange verifies the current bid/ask prices are within the position's
// configured min/max range. A quote that is not usable, above all one older than
// quote_quality.max_ticker_age, stops the open: it says nothing about the price
// now (issue #177). Returns (ok, reason).
func (t *Trader) checkPriceRange(ctx context.Context, p *domain.Position) (bool, string) {
	// No price limits configured — always pass.
	if p.PriceMin.IsZero() && p.PriceMax.IsZero() {
		return true, ""
	}

	// Fetch tickers for both exchanges.
	longTicker, err := t.fetchTicker(ctx, p.LongExchangeID, p.Symbol)
	if err != nil {
		// If we can't fetch ticker data, fail safe by stopping.
		return false, fmt.Sprintf("failed to fetch long ticker: %v", err)
	}
	shortTicker, err := t.fetchTicker(ctx, p.ShortExchangeID, p.Symbol)
	if err != nil {
		return false, fmt.Sprintf("failed to fetch short ticker: %v", err)
	}
	now := time.Now()
	if err := longTicker.CheckUsable(now, t.quality); err != nil {
		return false, fmt.Sprintf("the %s quote cannot be used: %v", p.LongExchangeID, err)
	}
	if err := shortTicker.CheckUsable(now, t.quality); err != nil {
		return false, fmt.Sprintf("the %s quote cannot be used: %v", p.ShortExchangeID, err)
	}

	// For the long leg (buying), the relevant price is the ask.
	// For the short leg (selling), the relevant price is the bid.
	longAsk := longTicker.Ask
	shortBid := shortTicker.Bid

	// Check the long leg (buying): ask must be within [min, max].
	if !p.PriceMin.IsZero() && longAsk.LessThan(p.PriceMin) {
		return false, fmt.Sprintf("long ask %s < price_min %s", longAsk, p.PriceMin)
	}
	if !p.PriceMax.IsZero() && longAsk.GreaterThan(p.PriceMax) {
		return false, fmt.Sprintf("long ask %s > price_max %s", longAsk, p.PriceMax)
	}

	// Check the short leg (selling): bid must be within [min, max].
	if !p.PriceMin.IsZero() && shortBid.LessThan(p.PriceMin) {
		return false, fmt.Sprintf("short bid %s < price_min %s", shortBid, p.PriceMin)
	}
	if !p.PriceMax.IsZero() && shortBid.GreaterThan(p.PriceMax) {
		return false, fmt.Sprintf("short bid %s > price_max %s", shortBid, p.PriceMax)
	}

	return true, ""
}

// fetchTicker reads a ticker for the given exchange and symbol from the market
// store.
func (t *Trader) fetchTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	if t.marketStore == nil {
		return nil, errors.New("no market data store")
	}
	ticker, err := t.marketStore.GetTicker(ctx, exchangeID, symbol)
	if err != nil {
		return nil, fmt.Errorf("read ticker %s/%s: %w", exchangeID, symbol, err)
	}
	if ticker == nil {
		return nil, fmt.Errorf("no ticker %s/%s", exchangeID, symbol)
	}
	return ticker, nil
}

// checkMarginCapital verifies that sufficient collateral is available on both
// exchanges before starting stepped execution. This is a pre-flight check —
// margin can change during execution due to fills.
func (t *Trader) checkMarginCapital(
	ctx context.Context,
	longExch, shortExch base.PrivateExchange,
	p *domain.Position,
) error {
	// Minimum required margin per exchange: position_notional / leverage.
	// For the pre-check we use half the margin capital per exchange as a heuristic
	// since the user declares total available collateral.
	half := p.MarginCapital.Div(decimal.NewFromInt(2))

	longBalances, err := longExch.FetchBalance(ctx)
	if err != nil {
		return fmt.Errorf("fetch long exchange balance: %w", err)
	}
	longCoin := pnl.SettleCurrency(p.LongExchangeID, p.Symbol)
	longFree := freeOf(longBalances, longCoin)
	if longFree.LessThan(half) {
		return fmt.Errorf("long exchange %s: available %s %s < required margin %s",
			p.LongExchangeID, longCoin, longFree, half)
	}

	shortBalances, err := shortExch.FetchBalance(ctx)
	if err != nil {
		return fmt.Errorf("fetch short exchange balance: %w", err)
	}
	shortCoin := pnl.SettleCurrency(p.ShortExchangeID, p.Symbol)
	shortFree := freeOf(shortBalances, shortCoin)
	if shortFree.LessThan(half) {
		return fmt.Errorf("short exchange %s: available %s %s < required margin %s",
			p.ShortExchangeID, shortCoin, shortFree, half)
	}

	t.logger.Info("margin capital check passed",
		"position_id", p.ID,
		"long_free", longFree,
		"short_free", shortFree,
		"required_per_side", half,
	)

	return nil
}

// freeOf finds the free balance of a coin in a balance slice, zero when it is
// not there.
func freeOf(balances []base.Balance, coin string) decimal.Decimal {
	for _, b := range balances {
		if b.Currency == coin {
			return b.Free
		}
	}
	return decimal.Zero
}

// configureExchangeWithLeverage sets margin mode and leverage on an exchange
// using per-position leverage rather than the global config. The mode is the
// configured one, or cross on a venue named in trader.cross_margin_exchanges.
func (t *Trader) configureExchangeWithLeverage(
	ctx context.Context,
	exch base.PrivateExchange,
	symbol string,
	leverage int,
) error {
	if mode := t.cfg.MarginModeFor(exch.ID()); mode != "" {
		if err := exch.SetMarginMode(ctx, symbol, mode, leverage); err != nil {
			return fmt.Errorf("set margin mode: %w", err)
		}
	}
	return nil
}

// vwapPrice computes the volume-weighted average price: totalCost / totalQty.
// Returns zero if totalQty is zero.
func vwapPrice(totalCost, totalQty decimal.Decimal) decimal.Decimal {
	if totalQty.IsZero() {
		return decimal.Zero
	}
	return totalCost.Div(totalQty)
}
