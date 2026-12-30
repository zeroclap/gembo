package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// runPositionReactor subscribes to exchange position state events published by
// the collector via Redis pubsub, updates the position in PG with the latest
// exchange state, and reacts to closures (auto-close remaining leg) and partial
// closes (rebalance the other leg).
func (t *Trader) runPositionReactor(ctx context.Context) error {
	channels := []string{rediskey.UserPositionStatePattern()}

	pubsub := t.redis.PSubscribe(ctx, channels...)
	defer pubsub.Close()

	ch := pubsub.Channel()

	t.logger.Info("position reactor started", "channels", channels)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-ch:
			if !ok {
				return nil
			}

			var event domain.ExchangePositionEvent
			if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
				t.logger.Warn("reactor: unmarshal position event", "error", err)
				continue
			}
			if event.UserID == "" {
				event.UserID = rediskey.UserIDFromChannel(msg.Channel)
			}

			if err := t.handlePositionEvent(ctx, &event); err != nil {
				t.logger.Error("reactor: handle position event",
					"exchange", event.ExchangeID,
					"symbol", event.Symbol,
					"side", event.Side,
					"error", err,
				)
			}
		}
	}
}

// handlePositionEvent processes a single position state update from an exchange.
// It finds the matching Gembo position, updates state, and reacts to closures.
//
// Reactions (rebalance / auto-close) run synchronously so that the DB is fully
// updated before the next event is processed. This prevents recursive cascading:
// our own rebalance order triggers a counter-exchange position event, but by the
// time the reactor processes it the FilledQty in PG already reflects the
// rebalance, so detectAction returns reactorActionNone.
// Events that arrive during the reaction simply buffer in the Redis pubsub
// channel and are drained afterward.
func (t *Trader) handlePositionEvent(ctx context.Context, event *domain.ExchangePositionEvent) error {
	t.reactMu.Lock()
	defer t.reactMu.Unlock()

	// An event that was read long ago says what the venue held then. Acting on it,
	// or recording it over what is known, is the reaction to old state that issue
	// #68 is about.
	if !t.feeds.recent(event) {
		return nil
	}

	filter := domain.PositionFilter{Symbol: event.Symbol}
	if event.UserID != "" {
		filter.UserID = event.UserID
	}
	filter.Status = []domain.PositionStatus{
		domain.PositionStatusOpen,
		domain.PositionStatusPartiallyOpen,
	}

	// Find open positions that match this exchange + symbol.
	positions, err := t.store.ListPositions(ctx, filter)
	if err != nil {
		return fmt.Errorf("list positions: %w", err)
	}

	for i := range positions {
		p := &positions[i]

		// A size change is running: its own fills are not a partial close.
		if _, held := t.held.Load(p.ID); held {
			continue
		}

		// Determine which leg this event belongs to.
		leg := t.matchLeg(p, event)
		t.logger.Debug("reactor: position leg", "position_id", p.ID, "leg", leg)
		if leg == "" {
			continue
		}

		if readBeforeFill(p, event) {
			t.logger.Debug("reactor: position read is older than the last fill",
				"position_id", p.ID, "leg", leg, "read_at", event.Timestamp, "last_fill_at", p.LastFillAt)
			continue
		}

		t.logger.Debug("reactor: position event matched",
			"position_id", p.ID,
			"exchange", event.ExchangeID,
			"symbol", event.Symbol,
			"leg", leg,
			"contracts", event.Contracts,
		)

		// Update the position state from the event.
		t.applyPositionEvent(p, event, leg)

		// Detect whether the event represents a closure or partial close.
		action := t.detectAction(p, event, leg)
		// Whatever is done about it, the venue may have taken the contracts
		// itself, which its trades say later (issue #221).
		var lost []domain.DealEvent
		if action != reactorActionNone {
			t.suspectLeg(p, leg, event.Contracts.String(), action == reactorActionAutoClose)
			lost = t.legLost(ctx, p, leg, event, action == reactorActionAutoClose)
		} else {
			t.forgetSuspicions(p.ID, leg)
			t.forgetLost(p.ID, leg)
		}

		// Persist updated state.
		if err := t.store.UpdatePosition(ctx, p, lost...); err != nil {
			t.logger.Error("reactor: update position",
				"position_id", p.ID, "error", err)
			continue
		}
		if len(lost) > 0 {
			t.noteLost(p.ID, leg, event.Contracts.String())
		}

		// React synchronously — the reactor loop blocks until the reaction
		// completes and the DB is up to date. This guarantees the next event
		// reads the correct FilledQty, eliminating recursive cascades.
		// The state above is recorded: the event is recent. An order is not started
		// unless both legs' feeds are current (feed_gate.go). Events read by
		// reconciliation come from the venue itself and are not held.
		if action != reactorActionNone && event.Source != domain.PositionEventSourceReconcile &&
			!t.feedReady(ctx, p, actionPath(action)) {
			continue
		}

		switch action {
		case reactorActionAutoClose:
			t.logger.Warn("reactor: leg closed externally, auto-closing remaining leg",
				"position_id", p.ID,
				"closed_leg", leg,
				"symbol", p.Symbol,
			)
			// WithoutCancel keeps the paths ctx came from, which the guard reads.
			t.autoCloseRemainingLeg(context.WithoutCancel(ctx), p, leg)

		case reactorActionRebalance:
			t.logger.Warn("reactor: leg partially closed, rebalancing other leg",
				"position_id", p.ID,
				"changed_leg", leg,
				"symbol", p.Symbol,
				"remaining_contracts", event.Contracts,
			)
			t.rebalanceOtherLeg(context.WithoutCancel(ctx), p, leg, event.Contracts)
		}
	}

	return nil
}

// fillSettle is how long after a fill a position read may still show what the
// venue held before it: a venue's position reply can trail its order reply, and
// a stream message can be delivered late.
const fillSettle = 2 * time.Second

// readBeforeFill says that event was read before the position's last fill, or so
// soon after it that it may not show it (issue #362). Such a read says a leg is
// smaller than it is, and the reactor would reduce the other leg to match, or
// close it: it is not used. A real loss in that span is seen by the next read.
// A reconciliation read comes from the venue at this process's own request, and
// an event of unknown age is left as it was.
func readBeforeFill(p *domain.Position, event *domain.ExchangePositionEvent) bool {
	if p.LastFillAt == nil || event.Timestamp.IsZero() || event.Source == domain.PositionEventSourceReconcile {
		return false
	}
	return event.Timestamp.Before(p.LastFillAt.Add(fillSettle))
}

// legLost is the event of contracts that the venue no longer holds of a leg
// while Gembo's records say it should (issue #356). It only says so: nothing is
// sent or held back because of it, whatever is then done about the loss. The
// reactor sees a loss again on every read of the feed until the records change,
// so it is written once for what the venue still holds: nil when it already is.
// The caller holds reactMu.
func (t *Trader) legLost(ctx context.Context, p *domain.Position, leg string, event *domain.ExchangePositionEvent,
	whole bool) []domain.DealEvent {
	if t.lost[suspectKey{p.ID, leg, event.Contracts.String()}] {
		return nil
	}
	base := event.BaseQty
	if base.IsZero() {
		base = contractsToBaseQty(event.Contracts, legContractSize(p, leg))
	}
	actor := actorFrom(ctx)
	if actor.Kind == domain.ActorPositionManager {
		actor.Kind = domain.ActorReactor
	}
	return []domain.DealEvent{dealevent.New(p, domain.EventLegLost, actor, domain.LegLostEvent{
		Leg: leg, Venue: event.ExchangeID,
		Contracts:          legContracts(p, leg).Sub(event.Contracts),
		RemainingContracts: event.Contracts,
		RemainingBaseQty:   base,
		Whole:              whole,
	})}
}

// noteLost remembers that a loss is on the deal's timeline. It is kept in memory
// alone: after a restart it is written once more, and the inbox holds one
// notification of it all the same. The caller holds reactMu.
func (t *Trader) noteLost(positionID, leg, left string) {
	if t.lost == nil {
		t.lost = make(map[suspectKey]bool)
	}
	t.lost[suspectKey{positionID, leg, left}] = true
}

// forgetLost is for a leg that the venue is seen to hold as recorded, so that a
// later loss is written even if it leaves as much. The caller holds reactMu.
func (t *Trader) forgetLost(positionID, leg string) {
	for key := range t.lost {
		if key.positionID == positionID && key.leg == leg {
			delete(t.lost, key)
		}
	}
}

// reactorAction represents what the reactor should do after processing an event.
type reactorAction int

const (
	reactorActionNone      reactorAction = iota
	reactorActionAutoClose               // one leg fully closed -> close other
	reactorActionRebalance               // one leg partially reduced -> reduce other
)

// actionPath is the order path that a reaction sends its orders on.
func actionPath(a reactorAction) orderguard.Path {
	if a == reactorActionRebalance {
		return orderguard.PathRebalance
	}
	return orderguard.PathAutoClose
}

// matchLeg returns "long" or "short" if this event matches a leg of the position,
// or "" if no match.
//
// Matching is based solely on exchange ID. In the funding rate arbitrage system
// each exchange holds exactly one side — the exchange ID uniquely identifies the
// leg. This avoids issues with exchanges that report an empty Side ("") when a
// position is fully closed, where there is no longer a direction to report.
func (t *Trader) matchLeg(p *domain.Position, event *domain.ExchangePositionEvent) string {
	if p.LongExchangeID == event.ExchangeID && (event.CredentialID == "" || p.LongCredentialID == event.CredentialID) {
		return "long"
	}
	if p.ShortExchangeID == event.ExchangeID && (event.CredentialID == "" || p.ShortCredentialID == event.CredentialID) {
		return "short"
	}
	return ""
}

// legState points at the live figures of one leg of a position.
type legState struct {
	contractSize, markPrice, unrealizedPnL, liquidationPrice, leverage, notional,
	initialMargin, maintenanceMargin, marginRatio, collateral *decimal.Decimal
	marginMode  *string
	adlQuantile *int
	readAt      **time.Time
}

func legStateOf(p *domain.Position, leg string) (legState, bool) {
	switch leg {
	case "long":
		return legState{
			contractSize: &p.LongContractSize, markPrice: &p.LongMarkPrice, unrealizedPnL: &p.LongUnrealizedPnL,
			liquidationPrice: &p.LongLiquidationPrice, leverage: &p.LongLeverage, notional: &p.LongNotional,
			initialMargin: &p.LongInitialMargin, maintenanceMargin: &p.LongMaintenanceMargin,
			marginRatio: &p.LongMarginRatio, collateral: &p.LongCollateral,
			marginMode: &p.LongMarginMode, adlQuantile: &p.LongAdlQuantile, readAt: &p.LongMarginReadAt,
		}, true
	case "short":
		return legState{
			contractSize: &p.ShortContractSize, markPrice: &p.ShortMarkPrice, unrealizedPnL: &p.ShortUnrealizedPnL,
			liquidationPrice: &p.ShortLiquidationPrice, leverage: &p.ShortLeverage, notional: &p.ShortNotional,
			initialMargin: &p.ShortInitialMargin, maintenanceMargin: &p.ShortMaintenanceMargin,
			marginRatio: &p.ShortMarginRatio, collateral: &p.ShortCollateral,
			marginMode: &p.ShortMarginMode, adlQuantile: &p.ShortAdlQuantile, readAt: &p.ShortMarginReadAt,
		}, true
	}
	return legState{}, false
}

// applyPositionEvent updates the position's live state fields from the event.
//
// A stream message states only what its venue puts in it (Binance's and Aster's
// have no mark price, liquidation price or margin figure), so from a stream a
// figure that is not stated is kept as it was (issue #352). A read of the
// position (REST, reconciliation) states all its venue has and replaces them: a
// figure it leaves out is one the venue does not state. So does any message of a
// leg with no contracts, which has no figures left. The margin mode is a setting
// and is kept by anything that does not say.
func (t *Trader) applyPositionEvent(p *domain.Position, event *domain.ExchangePositionEvent, leg string) {
	s, ok := legStateOf(p, leg)
	if !ok {
		return
	}
	partial := event.Source == domain.PositionEventSourceStream && !event.Contracts.IsZero()
	set := func(dst *decimal.Decimal, v decimal.Decimal) {
		if !partial || !v.IsZero() {
			*dst = v
		}
	}

	if event.ContractSize.IsPositive() {
		*s.contractSize = event.ContractSize
	}
	// Every venue's stream states it, and 0 is a value it can have.
	*s.unrealizedPnL = event.UnrealizedPnL
	set(s.markPrice, event.MarkPrice)
	set(s.liquidationPrice, event.LiquidationPrice)
	set(s.leverage, event.Leverage)
	set(s.notional, event.Notional)
	set(s.initialMargin, event.InitialMargin)
	set(s.maintenanceMargin, event.MaintenanceMargin)
	set(s.marginRatio, event.MarginRatio)
	set(s.collateral, event.Collateral)
	if event.MarginMode != "" {
		*s.marginMode = event.MarginMode
	}
	if event.AdlQuantile > 0 {
		*s.adlQuantile = event.AdlQuantile
	}
	if !event.Timestamp.IsZero() && (!partial || event.LiquidationPrice.IsPositive()) {
		at := event.Timestamp.UTC()
		*s.readAt = &at
	}
}

// detectAction compares event base quantity with stored base quantity to detect
// closures or partial closes across exchanges with different contract sizes.
func (t *Trader) detectAction(p *domain.Position, event *domain.ExchangePositionEvent, leg string) reactorAction {
	var (
		filledQty     decimal.Decimal
		filledBaseQty decimal.Decimal
	)
	switch leg {
	case "long":
		filledQty = p.LongFilledQty
		filledBaseQty = legBaseQty(p, "long")
	case "short":
		filledQty = p.ShortFilledQty
		filledBaseQty = legBaseQty(p, "short")
	}

	eventBaseQty := event.BaseQty
	if eventBaseQty.IsZero() && event.Contracts.GreaterThan(decimal.Zero) {
		eventBaseQty = contractsToBaseQty(event.Contracts, legContractSize(p, leg))
	}

	t.logger.Debug("-- detectAction --",
		"position_id", p.ID,
		"leg", leg,
		"filled_qty", filledQty,
		"filled_base_qty", filledBaseQty,
		"event_contracts", event.Contracts,
		"event_base_qty", eventBaseQty,
	)

	if filledBaseQty.IsZero() {
		// No filled qty recorded yet — position may still be opening.
		return reactorActionNone
	}

	// Full closure: contracts dropped to zero.
	if event.Contracts.IsZero() || eventBaseQty.IsZero() {
		return reactorActionAutoClose
	}

	// Partial close: base quantity reduced but not zero.
	// Use a small tolerance to avoid floating-point noise triggering rebalances.
	threshold := filledBaseQty.Mul(decimal.NewFromFloat(0.01)) // 1% tolerance
	diff := filledBaseQty.Sub(eventBaseQty)
	if diff.GreaterThan(threshold) {
		return reactorActionRebalance
	}

	t.logger.Debug("--- No Action! ---")
	return reactorActionNone
}

// autoCloseRemainingLeg closes the other leg of a position when one leg was
// closed externally (manually on exchange UI, or liquidated). It places a market
// order to close the remaining leg and updates the position to closed. Which of
// the two it was is found out apart from this (liquidation.go), and no order
// waits for it: the store makes "liquidated" the close reason when a liquidation
// is recorded, before this write or after it.
func (t *Trader) autoCloseRemainingLeg(ctx context.Context, p *domain.Position, closedLeg string) {
	ctx = orderguard.WithPath(ctx, orderguard.PathAutoClose)
	logger := t.logger.With(
		slog.String("position_id", p.ID),
		slog.String("symbol", p.Symbol),
		slog.String("closed_leg", closedLeg),
	)

	if closedLeg != "long" && closedLeg != "short" {
		logger.Error("reactor: unknown closed leg")
		return
	}
	remainLeg := otherLeg(closedLeg)
	remainQty := legContracts(p, remainLeg)
	// Recorded with whatever ends this, so that the close adds no write before
	// its order. Its time is when it was decided.
	requested := t.event(ctx, p, domain.EventCloseRequested, domain.CloseRequestedEvent{
		Reason: domain.CloseReasonAutoClose,
		Exit: &domain.ExitSnapshot{
			TakenAt: time.Now().UTC(), Source: domain.ExitInHand,
			Trigger: &domain.ExitTrigger{Rule: domain.TriggerLegGone},
		},
	})

	if remainQty.IsZero() {
		// Both legs are already closed — just update status.
		t.closePosition(ctx, p, domain.CloseReasonAutoClose, logger, requested)
		return
	}

	// Refused, the position stays open: the other leg is still at the venue.
	if err := t.guard.AllowReduce(ctx); err != nil {
		t.recordRefusal(ctx, p, fmt.Sprintf("auto-close of the %s leg", remainLeg), err, nil,
			orderIntent(p, remainLeg, "close", remainQty))
		return
	}
	// From here the position is closed only if the remaining leg is. Otherwise it
	// stays, holding that leg alone, for an operator to close.
	keep := func(cause error, events ...domain.DealEvent) {
		emptyOut(p, closedLeg)
		cause = fmt.Errorf("auto-close of the %s leg, after the %s leg was closed at the venue: %w", remainLeg, closedLeg, cause)
		logger.Error("reactor: auto-close failed", "error", cause)
		_ = t.keepOpen(ctx, p, cause, append([]domain.DealEvent{requested}, events...)...)
	}
	exch, err := t.tradingExchangeForLeg(ctx, p, remainLeg)
	if err != nil {
		keep(fmt.Errorf("%s exchange: %w", remainLeg, err))
		return
	}

	l := &closeLeg{name: remainLeg, exch: exch, record: orderIntent(p, remainLeg, "close", remainQty)}
	// Stored with its client order ID before it is sent (issue #67): an order that
	// cannot be asked for afterwards is not sent.
	if err := t.storeOrder(ctx, &l.record); err != nil {
		keep(fmt.Errorf("create auto-close order record: %w", err))
		return
	}
	logger.Info("reactor: placing auto-close order",
		"exchange", exch.ID(),
		"side", l.record.Side,
		"amount_contracts", remainQty,
	)
	t.sendClose(ctx, p, l)

	switch {
	case l.fill != nil:
		t.recordRealized(ctx, p, remainLeg, legEntryPrice(p, remainLeg), l.fill)
		recordExit(p, remainLeg, l.fill)
	case l.record.FilledQty.IsPositive(): // filled in part, then failed
		t.recordRealized(ctx, p, remainLeg, legEntryPrice(p, remainLeg), &l.record)
	}
	if l.err != nil {
		takeOffFilled(p, l)
		// An order whose result is unknown is not sent again, nor is the position
		// closed on it: it keeps the remaining leg, and the closed leg is off it, so
		// that the reactor does not close again. The next start asks the venue
		// (issue #67).
		keep(l.err, t.unknownOrders(ctx, p, sentOrder{&l.record, l.err})...)
		return
	}

	t.closePosition(ctx, p, domain.CloseReasonAutoClose, logger, requested)
}

// rebalanceOtherLeg reduces the other leg to match a partial close on one leg.
// The caller holds reactMu.
func (t *Trader) rebalanceOtherLeg(ctx context.Context, p *domain.Position, changedLeg string, remainingContracts decimal.Decimal) {
	ctx = orderguard.WithPath(ctx, orderguard.PathRebalance)
	logger := t.logger.With(
		slog.String("position_id", p.ID),
		slog.String("symbol", p.Symbol),
		slog.String("changed_leg", changedLeg),
	)

	var otherSide domain.OrderSide // Buy to reduce short, Sell to reduce long
	switch changedLeg {
	case "long":
		otherSide = domain.OrderSideBuy
	case "short":
		otherSide = domain.OrderSideSell
	default:
		logger.Error("reactor: unknown changed leg")
		return
	}
	reduced := otherLeg(changedLeg)

	// An earlier reduction that the position does not show yet is added to it
	// first, so that it is not made again (issue #368).
	if !t.settleOrders(ctx, p) {
		return
	}

	changedContractSize := legContractSize(p, changedLeg)
	remainingBaseQty := contractsToBaseQty(remainingContracts, changedContractSize)
	originalQty := legContracts(p, changedLeg)
	baseDelta := contractsToBaseQty(originalQty, changedContractSize).Sub(remainingBaseQty)
	if baseDelta.LessThanOrEqual(decimal.Zero) {
		logger.Debug("reactor: no reduction needed, base delta <= 0")
		return
	}

	// The other leg is never taken below what the changed leg still holds: past
	// that, a reduction would leave the legs unequal the other way.
	otherContractSize := legContractSize(p, reduced)
	otherCurrentBaseQty := legBaseQty(p, reduced)
	baseDelta = decimal.Min(baseDelta, otherCurrentBaseQty.Sub(remainingBaseQty))
	otherDeltaContracts := baseQtyToContracts(baseDelta, otherContractSize)

	// The position as it is once the changed leg holds what the venue reports.
	recordChanged := func() {
		if changedLeg == "long" {
			p.LongFilledQty, p.LongFilledBaseQty = remainingContracts, remainingBaseQty
		} else {
			p.ShortFilledQty, p.ShortFilledBaseQty = remainingContracts, remainingBaseQty
		}
		p.Status = domain.PositionStatusPartiallyOpen
	}

	// The other leg already holds no more than that, within the tolerance of
	// detectAction: there is nothing to send, only to record.
	if baseDelta.LessThanOrEqual(otherCurrentBaseQty.Mul(decimal.NewFromFloat(0.01))) {
		recordChanged()
		clearRebalanceNote(p)
		if err := t.store.ApplyFills(ctx, p.UserID, p, nil,
			t.event(ctx, p, domain.EventRebalanced, domain.RebalancedEvent{Leg: reduced})); err != nil {
			logger.Error("reactor: update position", "error", err)
			return
		}
		t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
		return
	}

	exch, err := t.tradingExchangeForLeg(ctx, p, reduced)
	if err != nil {
		logger.Error("reactor: get other exchange for rebalance", "error", err)
		return
	}

	// Refused, the recorded quantities stay as they are.
	if err := t.guard.AllowReduce(ctx); err != nil {
		t.recordRefusal(ctx, p, fmt.Sprintf("%s%s leg by %s contracts", rebalanceNote, reduced, otherDeltaContracts), err, nil,
			orderIntent(p, reduced, "close", otherDeltaContracts))
		return
	}

	logger.Info("reactor: placing rebalance order",
		"exchange", exch.ID(),
		"side", otherSide,
		"amount_contracts", otherDeltaContracts,
		"delta_contracts", otherDeltaContracts,
		"delta_base_qty", baseDelta,
	)

	// Unapplied until the position is written with it, so that a process that
	// stops in between finds it (issue #368).
	rec := orderIntent(p, reduced, "close", otherDeltaContracts)
	rec.RequestedBaseQty = baseDelta
	rec.Unapplied = true
	order, err := t.sendRecorded(ctx, exch, &rec, true)
	if err != nil {
		// The order may exist and the venue could not be asked: the recorded
		// quantities stay as they are, and the next position event asks again
		// before anything more is sent.
		if isUnknown(err) {
			logger.Error("reactor: rebalance order result unknown", "error", err)
			p.ErrorMessage = fmt.Sprintf("%s%s leg: %v", rebalanceNote, reduced, err)
			t.noteOnPosition(ctx, p, t.unknownOrders(ctx, p, sentOrder{&rec, err})...)
			return
		}
		// No order exists: there is nothing of it to add.
		if rec.ID != "" {
			if aerr := t.store.ApplyFills(ctx, p.UserID, nil, []string{rec.ID}); aerr != nil {
				logger.Warn("reactor: mark the rebalance order", "error", aerr)
			}
		}
		// If the position is already closed on this exchange, the reduce-only
		// order is correctly rejected. Log at info and skip.
		if isPositionAlreadyClosed(err) {
			logger.Info("reactor: other leg already closed on exchange, skipping rebalance",
				"exchange", exch.ID(),
			)
			return
		}

		logger.Error("reactor: rebalance order failed", "error", err)
		return
	}

	fill := t.fillOf(ctx, exch, p.Symbol, order)
	if fill != order {
		adoptOrder(&rec, fill)
		t.saveOrder(ctx, &rec)
	}
	t.recordRealized(ctx, p, reduced, legEntryPrice(p, reduced), fill)

	// Update filled quantities in the position.
	// The changed leg's qty comes from the event; the other leg is reduced by
	// the intended base delta rather than immediate order.FilledQty.
	//
	// Why delta instead of order.FilledQty: CreateMarketOrder may return
	// FilledQty=0 when the exchange acknowledges the order but hasn't confirmed
	// the fill yet (CCXT's Filled field is nil → floatToDecimal returns zero).
	// Using order.FilledQty=0 would leave the DB thinking the other leg is
	// unchanged, so the next position event from the counter-exchange still
	// shows a diff → triggering another rebalance → infinite cascade.
	//
	// Using delta is safe even if the order partially fills: the next position
	// event will report the actual contract count and detectAction will
	// reconcile accordingly.
	recordChanged()
	left := otherCurrentBaseQty.Sub(baseDelta)
	if reduced == "long" {
		p.LongFilledBaseQty, p.LongFilledQty = left, baseQtyToContracts(left, otherContractSize)
	} else {
		p.ShortFilledBaseQty, p.ShortFilledQty = left, baseQtyToContracts(left, otherContractSize)
	}
	clearRebalanceNote(p)
	rebalanced := t.event(ctx, p, domain.EventRebalanced, domain.RebalancedEvent{
		Leg: reduced, BaseQty: baseDelta, Contracts: otherDeltaContracts,
	})
	// ApplyFills keeps a position that was asked to close meanwhile closing.
	if err := t.store.ApplyFills(ctx, p.UserID, p, []string{rec.ID}, rebalanced); err != nil {
		logger.Error("reactor: update position after rebalance", "error", err)
		return
	}

	logger.Info("reactor: rebalance complete",
		"order_id", order.ExchangeOrderID,
		"filled_qty", order.FilledQty,
		"long_qty", p.LongFilledQty,
		"short_qty", p.ShortFilledQty,
	)

	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
}

// clearRebalanceNote drops from p's message what reducing the legs to match has
// made untrue.
func clearRebalanceNote(p *domain.Position) {
	clearGuardNote(p)
	if strings.HasPrefix(p.ErrorMessage, rebalanceNote) {
		p.ErrorMessage = ""
	}
	if legBaseQty(p, "long").Equal(legBaseQty(p, "short")) {
		p.ErrorMessage = strings.TrimSuffix(p.ErrorMessage, unequalNote)
	}
}

// closePosition marks a position as closed with the given reason and persists
// it, recording events before the close itself.
func (t *Trader) closePosition(ctx context.Context, p *domain.Position, reason domain.CloseReason, logger *slog.Logger,
	events ...domain.DealEvent) {
	now := time.Now().UTC()
	p.Status = domain.PositionStatusClosed
	p.ClosedAt = &now
	p.CloseReason = reason
	clearCloseFailure(p)
	clearGuardNote(p)

	// Compute final funding P&L.
	fundingPnL, err := t.store.SumFundingPnL(ctx, p.UserID, p.ID)
	if err != nil {
		logger.Warn("reactor: sum funding pnl on close", "error", err)
	} else {
		p.TotalFundingPnL = fundingPnL
	}

	if err := t.store.UpdatePosition(ctx, p, append(events, t.closedEvent(ctx, p, nil))...); err != nil {
		logger.Error("reactor: update position to closed", "error", err)
		return
	}

	logger.Info("reactor: position closed",
		"close_reason", reason,
		"total_funding_pnl", p.TotalFundingPnL,
	)

	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
}

// otherLeg returns the opposite leg name.
func otherLeg(leg string) string {
	if leg == "long" {
		return "short"
	}
	return "long"
}

func legContractSize(p *domain.Position, leg string) decimal.Decimal {
	if leg == "long" {
		return normalizeContractSize(p.LongContractSize)
	}
	return normalizeContractSize(p.ShortContractSize)
}

func legBaseQty(p *domain.Position, leg string) decimal.Decimal {
	if leg == "long" {
		if p.LongFilledBaseQty.GreaterThan(decimal.Zero) {
			return p.LongFilledBaseQty
		}
		return contractsToBaseQty(p.LongFilledQty, p.LongContractSize)
	}
	if p.ShortFilledBaseQty.GreaterThan(decimal.Zero) {
		return p.ShortFilledBaseQty
	}
	return contractsToBaseQty(p.ShortFilledQty, p.ShortContractSize)
}

// isPositionAlreadyClosed checks whether a CreateMarketOrder error indicates the
// position is already closed on the exchange (i.e. contracts are zero). This
// happens when a reduce-only order is rejected because there is nothing to
// reduce — an expected condition when the collector was down while a position
// was closed externally.
//
// Each exchange adapter detects the exchange-specific error variant (e.g.
// Bybit InvalidOrder, OKX ExchangeError 51169) and wraps it with
// base.ErrPositionAlreadyClosed, so the trader never needs to import CCXT.
func isPositionAlreadyClosed(err error) bool {
	return errors.Is(err, base.ErrPositionAlreadyClosed)
}
