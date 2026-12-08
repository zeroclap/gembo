package positionmanager

// What a close leaves behind, above all one that does not complete. Only an
// opening, open, partially open or closing position counts against the order
// guard's caps, is flattened and can be closed again, so a position that a venue
// may still hold is never marked failed by its close.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// closeFailedNote starts the message that a close which did not complete leaves
// on a position.
const closeFailedNote = "close failed: "

// closeLeg is one leg's part of a close.
type closeLeg struct {
	name   string               // "long" or "short"
	exch   base.PrivateExchange // nil when there is nothing to send
	record domain.ExchangeOrder
	fill   *domain.ExchangeOrder // nil while the leg is not closed
	err    error
}

// sendClose closes one leg and keeps on it what happened.
func (t *Trader) sendClose(ctx context.Context, p *domain.Position, l *closeLeg) {
	fill, err := t.closeAndPoll(ctx, l.exch, p.Symbol, l.record.Side,
		l.record.RequestedQty, legBaseQty(p, l.name), l.record.ContractSize, &l.record)
	switch {
	case err == nil:
		l.fill = fill
	// Closed at the venue before this (by hand while the app was down, say):
	// there is nothing to reduce, which is what was asked for.
	case isPositionAlreadyClosed(err):
		t.logger.Info(l.name+" leg already closed on exchange",
			"position_id", p.ID, "exchange", l.record.ExchangeID)
		l.record.Status = "closed"
		t.saveOrder(ctx, &l.record)
		l.fill = &domain.ExchangeOrder{}
	default:
		l.err = fmt.Errorf("close %s leg: %w", l.name, err)
	}
}

// saveOrder stores what has become of an order. A failure does not stop the
// trade that the record is of, but it is not silent.
func (t *Trader) saveOrder(ctx context.Context, o *domain.ExchangeOrder) {
	if err := t.store.UpdateOrder(ctx, o); err != nil {
		t.logger.Error("update order record", "position_id", o.PositionID,
			"exchange", o.ExchangeID, "order_id", o.ExchangeOrderID, "status", o.Status, "error", err)
	}
}

// closedEarlier reports whether an earlier close left nothing of a leg. Such a
// leg is not sent again: a venue nets a symbol, so a second reduce-only order
// could take from another position. A leg recorded as holding nothing with no
// fill to show for it is still sent, and the venue decides.
func (t *Trader) closedEarlier(ctx context.Context, p *domain.Position, leg string) (bool, error) {
	if legBaseQty(p, leg).IsPositive() {
		return false, nil
	}
	orders, err := t.store.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil {
		return false, err
	}
	for _, o := range orders {
		if o.Leg == leg && o.Action == "close" && (o.Status == "closed" || o.FilledQty.IsPositive()) {
			return true, nil
		}
	}
	return false, nil
}

// takeOffFilled leaves on a leg what its close order did not fill. An order
// whose result is unknown takes nothing off (issue #67).
func takeOffFilled(p *domain.Position, l *closeLeg) {
	var left decimal.Decimal
	switch {
	case l.exch == nil:
		return
	case l.fill != nil:
		left = decimal.Zero
	case l.record.FilledQty.IsPositive():
		left = decimal.Max(decimal.Zero, legContracts(p, l.name).Sub(l.record.FilledQty))
	default:
		return
	}
	base := contractsToBaseQty(left, legContractSize(p, l.name))
	if l.name == "long" {
		p.LongFilledQty, p.LongFilledBaseQty = left, base
		return
	}
	p.ShortFilledQty, p.ShortFilledBaseQty = left, base
}

// recordExit keeps the price and fees of the order that closed a leg. A reply
// that states neither leaves what an earlier one said.
func recordExit(p *domain.Position, leg string, fill *domain.ExchangeOrder) {
	if fill.AveragePrice.IsZero() && fill.FeeCost.IsZero() {
		return
	}
	if leg == "long" {
		p.LongExitPrice, p.LongCloseFees = fill.AveragePrice, fill.FeeCost
		return
	}
	p.ShortExitPrice, p.ShortCloseFees = fill.AveragePrice, fill.FeeCost
}

// keepOpen puts back a position whose close did not complete, to be closed
// again. It is marked, so that the spread monitor does not send the close again
// by itself.
func (t *Trader) keepOpen(ctx context.Context, p *domain.Position, cause error) error {
	p.Status = heldStatus(p)
	p.CloseReason = domain.CloseReasonFailed
	p.ErrorMessage = closeFailedNote + cause.Error()
	t.persistAndPublish(ctx, p)
	return cause
}

// heldStatus is the status of a position that is still held: partially_open when
// a leg holds nothing, or less than was asked for.
func heldStatus(p *domain.Position) domain.PositionStatus {
	for _, leg := range []string{"long", "short"} {
		held := legBaseQty(p, leg)
		if !held.IsPositive() || held.LessThan(p.RequestedBaseQty) {
			return domain.PositionStatusPartiallyOpen
		}
	}
	return domain.PositionStatusOpen
}

func clearCloseFailure(p *domain.Position) {
	if strings.HasPrefix(p.ErrorMessage, closeFailedNote) {
		p.ErrorMessage = ""
	}
}

func legContracts(p *domain.Position, leg string) decimal.Decimal {
	if leg == "long" {
		return p.LongFilledQty
	}
	return p.ShortFilledQty
}

// logUnfinished logs a request that did not go through. A refusal by the order
// guard is the guard doing its job, so it is a warning and not an error that
// would alert someone (issue #77). The refusals that mean the guard could not do
// that job, or that the code asked it wrongly, stay errors.
func (t *Trader) logUnfinished(ctx context.Context, msg, positionID string, err error) {
	level := slog.LevelError
	if refusal, ok := orderguard.AsRefusal(err); ok {
		switch refusal.Rule {
		case orderguard.RuleStateUnavailable, orderguard.RuleNotApproved,
			orderguard.RulePathUnknown, orderguard.RuleReadOnly:
		default:
			level = slog.LevelWarn
		}
	}
	t.logger.Log(ctx, level, msg, "position_id", positionID, "error", err)
}
