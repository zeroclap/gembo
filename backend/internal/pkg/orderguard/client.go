package orderguard

import (
	"context"
	"slices"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// Client is a private exchange client behind a Guard.
//
// The adapter is a named field with every method written out, not an embedded
// interface: a method added to base.PrivateExchange stops this from compiling
// until someone decides how the guard treats it.
type Client struct {
	ex    base.PrivateExchange
	guard *Guard
}

var (
	_ base.PrivateExchange        = (*Client)(nil)
	_ base.PositionStreamReporter = (*Client)(nil)
)

// Wrap puts ex behind g. A nil g gives a client that only reads. A client that
// is already wrapped is returned as it is, so that no caller can swap the guard
// of a client it was handed.
func Wrap(ex base.PrivateExchange, g *Guard) base.PrivateExchange {
	if c, ok := ex.(*Client); ok {
		return c
	}
	return &Client{ex: ex, guard: g}
}

// CreateMarketOrder opens or increases exposure, so it needs an approval.
func (c *Client) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	if err := c.guard.sendable(ctx); err != nil {
		return nil, err
	}
	if err := c.guard.takeOrder(ctx, c.ex.ID(), symbol, side, amount); err != nil {
		return nil, err
	}
	return c.ex.CreateMarketOrder(ctx, symbol, side, amount, clientOrderID)
}

// CloseMarketOrder is reduce-only.
func (c *Client) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	if err := c.guard.sendable(ctx); err != nil {
		return nil, err
	}
	return c.ex.CloseMarketOrder(ctx, symbol, side, amount, clientOrderID)
}

// SetMarginMode sets the leverage new exposure is held at, so it needs an
// approval.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	if err := c.guard.sendable(ctx); err != nil {
		return err
	}
	if err := c.guard.takeMargin(ctx, c.ex.ID(), symbol, leverage); err != nil {
		return err
	}
	return c.ex.SetMarginMode(ctx, symbol, mode, leverage)
}

// TransferIsolatedMargin adds margin like a close, and never removes it. An
// automatic top-up needs an approval too (ApproveTopUp), so that the caps of
// top-ups hold whatever asks for it.
func (c *Client) TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error {
	if err := c.guard.sendable(ctx); err != nil {
		return err
	}
	if !(amount > 0) {
		return refuse(RuleMarginRemoval, "%g would remove margin, which raises the leverage; the guard cannot check that against the cap", amount)
	}
	if slices.Contains(pathsFrom(ctx), PathMarginTopUp) {
		if err := c.guard.takeTopUp(ctx, c.ex.ID(), symbol, side, amount); err != nil {
			return err
		}
	}
	return c.ex.TransferIsolatedMargin(ctx, symbol, side, amount)
}

// The rest only reads.

func (c *Client) ID() string                    { return c.ex.ID() }
func (c *Client) Run(ctx context.Context) error { return c.ex.Run(ctx) }
func (c *Client) HasCredentials() bool          { return c.ex.HasCredentials() }
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	return c.ex.Markets(ctx)
}
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	return c.ex.Tickers(ctx, symbols)
}
func (c *Client) FundingRates(ctx context.Context) (<-chan domain.FundingRate, error) {
	return c.ex.FundingRates(ctx)
}
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	return c.ex.Positions(ctx)
}

// PositionStream reports on the adapter's position stream, if it has one.
func (c *Client) PositionStream() wsfeed.Snapshot {
	if r, ok := c.ex.(base.PositionStreamReporter); ok {
		return r.PositionStream()
	}
	return wsfeed.Snapshot{}
}

func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	return c.ex.Balances(ctx)
}
func (c *Client) FundingHistory(ctx context.Context) (<-chan []base.FundingHistoryEntry, error) {
	return c.ex.FundingHistory(ctx)
}
func (c *Client) FetchOrder(ctx context.Context, orderID, symbol string) (*domain.ExchangeOrder, error) {
	return c.ex.FetchOrder(ctx, orderID, symbol)
}
func (c *Client) FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	return c.ex.FetchOrderByClientID(ctx, clientOrderID, symbol)
}

func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	return c.ex.FetchTrades(ctx, q)
}
func (c *Client) FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	return c.ex.FetchLedger(ctx, q)
}
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	return c.ex.FetchPosition(ctx, symbol)
}
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	return c.ex.FetchPositions(ctx)
}
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	return c.ex.FetchBalance(ctx)
}
