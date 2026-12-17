package positionmanager

// This file tells a leg that the venue liquidated, or auto-deleveraged, from one
// closed by hand (issue #221). The position feed says only that contracts are
// gone. Why is in the venue's own trades, which are read after the fact, by the
// client that can send nothing: no order waits for it and none is decided by it,
// so it is the same whether auto-close is on or off.
//
// It runs in the fill sync's loop. A leg is suspected when the reactor sees it
// lose contracts that no order of Gembo's took, and when the fill sync finds the
// trades behind such contracts, which also covers what happened while this
// process was down and what left a leg as Gembo was closing it.
//
// What it cannot see: a venue lists a trade a moment after it, so the looks stop
// after fillRetryDelays; only the trades of the last tradeLookback are read; and
// a leg whose credential can no longer be read is not looked at.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// settledLeft is the suspectKey.left of a suspicion that the fill sync raised.
const settledLeft = "settled"

// suspectKey is one loss of contracts, so that the reactor, which sees it again
// on every read of the feed, has it looked at once. left is what the venue still
// holds: a second partial liquidation leaves less, and is another one. It is
// remembered until the venue is seen to hold the leg as recorded again.
type suspectKey struct {
	positionID, leg, left string
}

// suspect is a leg to look at.
type suspect struct {
	ref  domain.PositionRef
	leg  string
	gone bool // nothing of the leg is left at the venue
	// due is when to look next; zero once there is nothing more to do.
	due     time.Time
	attempt int
}

// suspectLeg queues a look at a leg that lost contracts no order of Gembo's took.
// It only notes it, so that the caller, which may be about to send an order, does
// not wait.
func (t *Trader) suspectLeg(p *domain.Position, leg, left string, gone bool) {
	if t.pnl == nil {
		return // no fill sync runs to look
	}
	t.suspectMu.Lock()
	defer t.suspectMu.Unlock()
	key := suspectKey{p.ID, leg, left}
	// The fill sync raises one only for trades it has not seen before, so a look
	// that is over does not stand in its way.
	if s, known := t.suspects[key]; known && (left != settledLeft || !s.due.IsZero()) {
		return
	}
	if t.suspects == nil {
		t.suspects = make(map[suspectKey]*suspect)
	}
	t.suspects[key] = &suspect{
		ref:  domain.PositionRef{UserID: p.UserID, PositionID: p.ID},
		leg:  leg,
		gone: gone,
		due:  time.Now().Add(fillSyncDelay),
	}
}

// forgetSuspicions drops the looks that are over at a leg that the venue holds
// as recorded, so that a later loss is looked at even if it leaves as much.
func (t *Trader) forgetSuspicions(positionID, leg string) {
	t.suspectMu.Lock()
	defer t.suspectMu.Unlock()
	for key, s := range t.suspects {
		if key.positionID == positionID && key.leg == leg && s.due.IsZero() {
			delete(t.suspects, key)
		}
	}
}

// checkSuspects looks at the legs that are due.
func (t *Trader) checkSuspects(ctx context.Context, now time.Time) {
	var due []*suspect
	t.suspectMu.Lock()
	for _, s := range t.suspects {
		if !s.due.IsZero() && !now.Before(s.due) {
			due = append(due, s)
		}
	}
	t.suspectMu.Unlock()

	// Only this loop changes a suspect after it was added.
	for _, s := range due {
		if ctx.Err() != nil {
			return
		}
		found, err := t.checkLiquidation(ctx, s)
		next := time.Time{}
		switch {
		case found:
		case s.attempt < len(fillRetryDelays):
			next = time.Now().Add(fillRetryDelays[s.attempt])
			s.attempt++
		case err != nil:
			t.logger.Error("could not check whether a leg was liquidated",
				"position_id", s.ref.PositionID, "leg", s.leg, "error", err)
		default:
			t.logger.Info("no liquidation in the venue's trades: the leg is taken as reduced by the account",
				"position_id", s.ref.PositionID, "leg", s.leg)
		}
		if err != nil && !next.IsZero() {
			t.logger.Warn("liquidation check, to be tried again",
				"position_id", s.ref.PositionID, "leg", s.leg, "error", err)
		}
		t.suspectMu.Lock()
		s.due = next
		t.suspectMu.Unlock()
	}
}

// checkLiquidation reads the venue's trades of a suspected leg and records those
// the venue made itself. It reports whether there is nothing more to look for.
func (t *Trader) checkLiquidation(ctx context.Context, s *suspect) (bool, error) {
	p, err := t.store.GetPosition(ctx, s.ref.UserID, s.ref.PositionID)
	if err != nil {
		return false, fmt.Errorf("get position: %w", err)
	}
	if p == nil {
		return true, nil
	}
	closing, err := t.closingTrades(ctx, p, s.leg)
	if err != nil {
		return false, err
	}
	// What took the last of the leg decides why the position ends.
	whole := s.gone && len(closing) > 0 && closing[len(closing)-1].Forced != ""
	events, leg := t.liquidations(ctx, p, s.leg, whole, closing)
	if len(events) == 0 {
		return false, nil
	}
	changed, err := t.store.RecordLiquidation(ctx, p.UserID, p.ID, []domain.LegLiquidation{leg}, events...)
	if err != nil {
		return false, fmt.Errorf("record liquidation: %w", err)
	}
	if !changed {
		return true, nil // the other way of finding it got there first
	}
	contracts := decimal.Zero
	for _, tr := range closing {
		if tr.Forced != "" {
			contracts = contracts.Add(tr.Amount)
		}
	}
	msg := "liquidation detected: the venue closed contracts of a leg"
	if leg.Kind == domain.ForcedADL {
		msg = "auto-deleveraging detected: the venue closed contracts of a leg"
	}
	t.logger.Error(msg,
		"position_id", p.ID, "symbol", p.Symbol, "leg", s.leg, "exchange", legVenue(p, s.leg),
		"kind", leg.Kind, "contracts", contracts, "whole_leg", leg.Whole)
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	return true, nil
}

// closingTrades are the venue's trades that may have taken contracts off a leg of
// p, oldest first: on the closing side, made while it was held, and not another
// position's.
func (t *Trader) closingTrades(ctx context.Context, p *domain.Position, leg string) ([]base.Trade, error) {
	exch, err := t.readingExchangeForLeg(ctx, p, leg)
	if err != nil {
		return nil, fmt.Errorf("%s leg: %w", leg, err)
	}
	// From before the first order. A venue answers for a few days from the start.
	since := p.CreatedAt.Add(-orderClockSkew)
	if earliest := time.Now().Add(-tradeLookback); since.Before(earliest) {
		since = earliest
	}
	trades, err := exch.FetchTrades(ctx, base.TradeQuery{Symbol: p.Symbol, Since: since})
	if err != nil {
		return nil, fmt.Errorf("%s leg: %w", leg, err)
	}
	orderIDs, tradeIDs, err := t.pnl.ClaimedTrades(ctx, p.UserID, legVenue(p, leg), p.Symbol)
	if err != nil {
		return nil, fmt.Errorf("%s leg: %w", leg, err)
	}
	// What this position holds already is its own.
	orders, err := t.store.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, fmt.Errorf("list orders: %w", err)
	}
	for _, o := range orders {
		delete(orderIDs, o.ExchangeOrderID)
	}
	fills, err := t.pnl.ListFills(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, fmt.Errorf("list fills: %w", err)
	}
	for _, f := range fills {
		delete(tradeIDs, f.TradeID)
	}

	closing := domain.OrderSideSell
	if leg == "short" {
		closing = domain.OrderSideBuy
	}
	out := slices.DeleteFunc(slices.Clone(trades), func(tr base.Trade) bool {
		return tr.Side != closing || tr.Timestamp.Before(since) || tradeIDs[tr.ID] || orderIDs[tr.OrderID] ||
			(p.ClosedAt != nil && tr.Timestamp.After(p.ClosedAt.Add(orderClockSkew)))
	})
	slices.SortStableFunc(out, func(a, b base.Trade) int { return a.Timestamp.Compare(b.Timestamp) })
	return out, nil
}

// liquidations is an event for each order of the venue's own among the closing
// trades of a leg, and what they come to on the position.
func (t *Trader) liquidations(
	ctx context.Context,
	p *domain.Position,
	leg string,
	whole bool,
	closing []base.Trade,
) ([]domain.DealEvent, domain.LegLiquidation) {
	var order []string
	found := map[string]*domain.LiquidationEvent{}
	value := map[string]decimal.Decimal{}
	sum := domain.LegLiquidation{Leg: leg, Whole: whole}
	for _, tr := range closing {
		if tr.Forced == "" {
			continue
		}
		id := tr.OrderID
		if id == "" {
			id = tr.ID
		}
		e := found[id]
		if e == nil {
			e = &domain.LiquidationEvent{Leg: leg, Venue: legVenue(p, leg), Kind: tr.Forced, VenueOrderID: id}
			found[id] = e
			order = append(order, id)
		}
		e.At = tr.Timestamp
		e.Contracts = e.Contracts.Add(tr.Amount)
		value[id] = value[id].Add(tr.Amount.Mul(tr.Price))
		sum.Kind, sum.At = tr.Forced, tr.Timestamp
	}
	events := make([]domain.DealEvent, 0, len(order))
	for _, id := range order {
		e := found[id]
		e.BaseQty = contractsToBaseQty(e.Contracts, legContractSize(p, leg))
		if e.Contracts.IsPositive() {
			e.Price = value[id].Div(e.Contracts)
		}
		events = append(events, t.event(ctx, p, domain.EventLiquidation, *e))
	}
	return events, sum
}

// legVenue is the venue of a leg of p.
func legVenue(p *domain.Position, leg string) string {
	if leg == "long" {
		return p.LongExchangeID
	}
	return p.ShortExchangeID
}
