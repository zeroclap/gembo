package positionmanager

// How position-manager meets the order guard (internal/pkg/orderguard, issue
// #66). The guard sits inside every exchange client, so nothing here can send
// what it refuses. What is here asks first, so that neither leg of a pair is
// sent when the answer is no, records the refusal on the position, and counts
// the realized loss that the daily cap is judged on.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// dryRunStatus marks an order record that dry_run wrote: it was never sent.
const dryRunStatus = "dry_run"

// guardNote is in every message the guard leaves on a position.
const guardNote = domain.GuardRefusedText

// approveOpen asks for everything that opening these portions sends: an order on
// each leg per portion and, when margin is set, the margin settings.
func (t *Trader) approveOpen(ctx context.Context, p *domain.Position, margin bool, baseQtys ...decimal.Decimal) (context.Context, error) {
	return t.guard.Approve(ctx, t.openRequest(p, margin, baseQtys...))
}

// openRequest is what approveOpen asks the guard for.
func (t *Trader) openRequest(p *domain.Position, margin bool, baseQtys ...decimal.Decimal) orderguard.Request {
	leg := func(name, venue string, side domain.OrderSide) orderguard.Leg {
		cs := legContractSize(p, name)
		orders := make([]decimal.Decimal, len(baseQtys))
		for i, q := range baseQtys {
			orders[i] = baseQtyToContracts(q, cs)
		}
		return orderguard.Leg{Name: name, Venue: venue, Side: side, ContractSize: cs, Orders: orders}
	}
	return orderguard.Request{
		UserID:      p.UserID,
		PositionID:  p.ID,
		Symbol:      p.Symbol,
		Leverage:    t.resolveLeverage(p),
		NewPosition: true,
		Margin:      margin,
		Legs: []orderguard.Leg{
			leg("long", p.LongExchangeID, domain.OrderSideBuy),
			leg("short", p.ShortExchangeID, domain.OrderSideSell),
		},
	}
}

// orderIntent is the record of one order on a leg: action "open" buys the long
// leg and sells the short one, "close" is the other way round.
func orderIntent(p *domain.Position, leg, action string, contracts decimal.Decimal) domain.ExchangeOrder {
	venue, side := p.LongExchangeID, domain.OrderSideBuy
	if leg == "short" {
		venue, side = p.ShortExchangeID, domain.OrderSideSell
	}
	if action == "close" {
		side = oppositeSide(side)
	}
	cs := legContractSize(p, leg)
	return domain.ExchangeOrder{
		UserID:           p.UserID,
		PositionID:       p.ID,
		ExchangeID:       venue,
		Symbol:           p.Symbol,
		Side:             side,
		Leg:              leg,
		Action:           action,
		RequestedQty:     contracts,
		RequestedBaseQty: contractsToBaseQty(contracts, cs),
		ContractSize:     cs,
		Status:           "pending",
	}
}

func oppositeSide(s domain.OrderSide) domain.OrderSide {
	if s == domain.OrderSideBuy {
		return domain.OrderSideSell
	}
	return domain.OrderSideBuy
}

// openIntents and closeIntents are what dry_run records for a whole pair.
func openIntents(p *domain.Position, baseQtys ...decimal.Decimal) []domain.ExchangeOrder {
	var out []domain.ExchangeOrder
	for _, q := range baseQtys {
		for _, leg := range []string{"long", "short"} {
			out = append(out, orderIntent(p, leg, "open", baseQtyToContracts(q, legContractSize(p, leg))))
		}
	}
	return out
}

func closeIntents(p *domain.Position) []domain.ExchangeOrder {
	var out []domain.ExchangeOrder
	for _, leg := range []string{"long", "short"} {
		if held := legContracts(p, leg); held.IsPositive() {
			out = append(out, orderIntent(p, leg, "close", held))
		}
	}
	return out
}

func (t *Trader) recordDryRun(ctx context.Context, orders []domain.ExchangeOrder) {
	for i := range orders {
		orders[i].Status = dryRunStatus
		if err := t.store.CreateOrder(ctx, &orders[i]); err != nil {
			t.logger.Error("record dry-run order", "position_id", orders[i].PositionID, "error", err)
		}
	}
}

// refuseOpen fails a position whose first order the guard refused. Nothing was
// sent to either venue.
func (t *Trader) refuseOpen(ctx context.Context, p *domain.Position, refusal error, baseQtys ...decimal.Decimal) error {
	if orderguard.IsDryRun(refusal) {
		t.recordDryRun(ctx, openIntents(p, baseQtys...))
	}
	return t.failPosition(ctx, p, fmt.Errorf("open not sent: %w", refusal),
		t.notSent(ctx, p, "open", domain.RuleOrderGuard, refusal))
}

// recordRefusal notes on a position that something was not sent, and in dry_run
// records the orders that would have been. It does nothing, and returns false,
// when the position already says so: an automatic path asks again on every
// event. The write that notes it records a not_sent event, then events, and
// changes nothing else of the position.
func (t *Trader) recordRefusal(ctx context.Context, p *domain.Position, what string, refusal error,
	events []domain.DealEvent, wouldSend ...domain.ExchangeOrder) bool {
	events, news := t.noteRefusal(ctx, p, what, refusal, events, wouldSend...)
	if news {
		t.noteOnPosition(ctx, p, events...)
	}
	return news
}

// noteRefusal puts the refusal on p and returns the events that the caller's
// write of it records. It returns false, and leaves p, when p already says so.
func (t *Trader) noteRefusal(ctx context.Context, p *domain.Position, what string, refusal error,
	events []domain.DealEvent, wouldSend ...domain.ExchangeOrder) ([]domain.DealEvent, bool) {
	note := what + domain.ChangeNotSentNote + refusal.Error()
	if p.ErrorMessage == note {
		return nil, false
	}
	t.logger.Warn("order guard: not sent", "position_id", p.ID, "what", what, "error", refusal)
	p.ErrorMessage = note
	if orderguard.IsDryRun(refusal) {
		t.recordDryRun(ctx, wouldSend)
	}
	return append([]domain.DealEvent{t.notSent(ctx, p, what, domain.RuleOrderGuard, refusal)}, events...), true
}

// noteOnPosition writes p's message, and nothing else of p, onto the position as
// it is now, with the events of it. For what moved no contracts: p may have been
// read before a close was asked for, and writing it whole would put the position
// back to open and drop the close (issue #370).
func (t *Trader) noteOnPosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) {
	note := p.ErrorMessage
	_, err := t.store.ChangePosition(context.WithoutCancel(ctx), p.UserID, p.ID,
		func(row *domain.Position) ([]domain.DealEvent, error) {
			row.ErrorMessage = note
			return events, nil
		})
	if err != nil {
		t.logger.Error("update position", "position_id", p.ID, "error", err)
	}
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
}

func (t *Trader) persistAndPublish(ctx context.Context, p *domain.Position, events ...domain.DealEvent) {
	if err := t.store.UpdatePosition(ctx, p, events...); err != nil {
		t.logger.Error("update position", "position_id", p.ID, "error", err)
	}
	t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
}

func clearGuardNote(p *domain.Position) {
	if strings.Contains(p.ErrorMessage, guardNote) {
		p.ErrorMessage = ""
	}
}

// closePath is what asked for a position that is closing to be closed: an
// automatic path marks it with its reason.
func closePath(reason domain.CloseReason) orderguard.Path {
	switch reason {
	case domain.CloseReasonTargetReached, domain.CloseReasonStopLoss, domain.CloseReasonTimeout:
		return orderguard.PathSpreadMonitor
	case domain.CloseReasonExitRule, domain.CloseReasonExitStopLoss, domain.CloseReasonExitMaxHold:
		return orderguard.PathExitOrder
	case domain.CloseReasonLiquidationRisk:
		return orderguard.PathMarginClose
	}
	return orderguard.PathOperator
}

// refuseClose puts a closing position back, still held, so that it can be closed
// again. The mark of an earlier failed close stays: nothing has been closed since.
func (t *Trader) refuseClose(ctx context.Context, p *domain.Position, refusal error) error {
	p.Status = heldStatus(p)
	if p.CloseReason != domain.CloseReasonFailed {
		p.CloseReason = ""
	}
	notSent := t.event(ctx, p, domain.EventCloseNotSent, domain.ErrorEvent{Error: refusal.Error()})
	// The whole position is written: it goes back from closing.
	events, news := t.noteRefusal(ctx, p, "close", refusal, []domain.DealEvent{notSent}, closeIntents(p)...)
	if !news {
		events = []domain.DealEvent{notSent}
	}
	t.persistAndPublish(ctx, p, events...)
	return fmt.Errorf("close not sent: %w", refusal)
}

// Polls for the price of a reduce-only order whose reply states none.
const (
	fillPollInterval = 500 * time.Millisecond
	maxFillPolls     = 6
)

// fillOf returns the order with its fill price, asking the venue for it when the
// reply to the order did not say.
func (t *Trader) fillOf(ctx context.Context, exch base.PrivateExchange, symbol string, order *domain.ExchangeOrder) *domain.ExchangeOrder {
	if order == nil || (order.AveragePrice.IsPositive() && order.FilledQty.IsPositive()) {
		return order
	}
	for range maxFillPolls {
		select {
		case <-ctx.Done():
			return order
		case <-time.After(fillPollInterval):
		}
		fetched, err := exch.FetchOrder(ctx, order.ExchangeOrderID, symbol)
		if err == nil && fetched != nil && fetched.Status != "open" && fetched.AveragePrice.IsPositive() {
			return fetched
		}
	}
	return order
}

// recordRealized counts the price P&L of a reduce-only fill against the daily
// realized loss cap. entry is the price the reduced quantity was opened at.
func (t *Trader) recordRealized(ctx context.Context, p *domain.Position, leg string, entry decimal.Decimal, fill *domain.ExchangeOrder) {
	if fill == nil || !fill.AveragePrice.IsPositive() || !fill.FilledQty.IsPositive() || !entry.IsPositive() {
		t.logger.Error("realized P&L unknown: not counted against the daily loss cap",
			"position_id", p.ID, "leg", leg)
		return
	}
	pnl := fill.AveragePrice.Sub(entry).Mul(contractsToBaseQty(fill.FilledQty, legContractSize(p, leg)))
	venue := p.LongExchangeID
	if leg == "short" {
		pnl, venue = pnl.Neg(), p.ShortExchangeID
	}
	err := t.guard.RecordRealized(context.WithoutCancel(ctx), domain.RealizedPnL{
		PositionID: p.ID, ExchangeID: venue, Leg: leg, PnL: pnl,
	})
	if err != nil {
		t.logger.Error("count realized loss", "position_id", p.ID, "leg", leg, "pnl", pnl, "error", err)
	}
}

func legEntryPrice(p *domain.Position, leg string) decimal.Decimal {
	if leg == "long" {
		return p.LongEntryPrice
	}
	return p.ShortEntryPrice
}
