package positionmanager

import (
	"context"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

// orderLimits is what the orders of one position are checked against: both
// venues' markets, with the contract sizes the orders are converted with (issue
// #48). The API checks a size when the position is created, but a market can
// change and a size in money is only converted to a quantity here, so every
// order is checked again, just before it is sent.
type orderLimits struct {
	long, short domain.Market
}

// loadOrderLimits reads both venues' markets from the market store. Without them
// the size cannot be checked, and no order is sent on a size nobody checked.
func (t *Trader) loadOrderLimits(ctx context.Context, p *domain.Position, longContractSize, shortContractSize decimal.Decimal) (*orderLimits, error) {
	if t.marketStore == nil {
		return nil, errors.New("no market data store, so the order size cannot be checked against the venues' limits")
	}
	load := func(exchangeID string, contractSize decimal.Decimal) (domain.Market, error) {
		m, err := t.marketStore.GetMarket(ctx, exchangeID, p.Symbol)
		if err != nil {
			return domain.Market{}, fmt.Errorf("get market %s/%s: %w", exchangeID, p.Symbol, err)
		}
		if m == nil {
			return domain.Market{}, fmt.Errorf("market %s/%s not found", exchangeID, p.Symbol)
		}
		// The order is converted to contracts with the position's contract size,
		// so that is the one it is checked with.
		m.ContractSize = contractSize
		return *m, nil
	}

	long, err := load(p.LongExchangeID, longContractSize)
	if err != nil {
		return nil, err
	}
	short, err := load(p.ShortExchangeID, shortContractSize)
	if err != nil {
		return nil, err
	}
	return &orderLimits{long: long, short: short}, nil
}

// step is the base quantity both venues' orders are a whole number of steps of.
func (l *orderLimits) step() decimal.Decimal { return ordersize.CommonStep(l.long, l.short) }

// floorTo is the step that a position's orders are floored to, or zero for none.
// Only a size in money is: it has no quantity until it is converted at a price,
// so the quantity is the largest whole number of steps on both venues that fits,
// which never trades more than was asked for. A quantity is never rounded.
func (l *orderLimits) floorTo(p *domain.Position) decimal.Decimal {
	if p.SizeType == domain.SizeTypePrice {
		return l.step()
	}
	return decimal.Zero
}

// checkOrders returns an error naming every limit that one of the orders, each
// sent to both venues, would break. Nothing is rounded: a size the venue would
// not take is refused, and no order has been sent when this returns.
func (t *Trader) checkOrders(ctx context.Context, p *domain.Position, l *orderLimits, orders ...decimal.Decimal) error {
	long := ordersize.NewLeg(l.long, t.limitTicker(ctx, p.LongExchangeID, p.Symbol))
	short := ordersize.NewLeg(l.short, t.limitTicker(ctx, p.ShortExchangeID, p.Symbol))
	violations := ordersize.CheckPlan(orders, long, short)
	if len(violations) == 0 {
		return nil
	}
	return fmt.Errorf("order size rejected, no order was sent: %s", ordersize.Describe(violations))
}

// limitTicker reads the ticker a venue's minimum cost and notional are judged
// at. A venue with no ticker has no price, which only matters if it has such a
// minimum: the check then reports that it has no price to check against.
func (t *Trader) limitTicker(ctx context.Context, exchangeID, symbol string) *domain.Ticker {
	tk, err := t.marketStore.GetTicker(ctx, exchangeID, symbol)
	if err != nil {
		t.logger.Warn("order limits: read ticker", "exchange", exchangeID, "symbol", symbol, "error", err)
		return nil
	}
	return tk
}
