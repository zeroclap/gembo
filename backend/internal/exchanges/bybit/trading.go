package bybit

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	balancePollInterval        = 15 * time.Second
	fundingHistoryPollInterval = 2 * time.Minute
	fundingHistoryFetchLimit   = int64(200)
	tradesFetchLimit           = int64(100) // the most one page holds
)

// isPositionAlreadyClosed checks whether a CCXT error from Bybit indicates
// that a reduce-only order was rejected because the position is already at zero.
func isPositionAlreadyClosed(err error) bool {
	ccxtErr, ok := err.(*ccxt.Error)
	if !ok {
		return false
	}
	return ccxtErr.Type == "InvalidOrder"
}

// HasCredentials returns true if API credentials are configured.
func (c *Client) HasCredentials() bool {
	return c.apiKey != "" && c.secret != ""
}

// duplicateCode is the code in which Bybit refuses an order whose client
// order ID is in use: retCode 110072, "OrderLinkedID is duplicate".
const duplicateCode = "110072"

// orderParams are the CCXT params of a market order. CCXT sends "clientOrderId"
// as `orderLinkId`.
func orderParams(clientOrderID string, reduceOnly bool) map[string]any {
	params := map[string]any{"clientOrderId": clientOrderID}
	if reduceOnly {
		params["reduceOnly"] = true
	}
	return params
}

// CreateMarketOrder places a market order on Bybit. A call that fails with
// neither ErrOrderRejected nor ErrDuplicateClientOrderID may still have placed
// the order: see FetchOrderByClientID.
func (c *Client) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("bybit create market order %s %s", side, symbol)
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	order, err := c.api.CreateOrder(symbol, "market", string(side), amount,
		ccxt.WithCreateOrderParams(orderParams(clientOrderID, false)))
	if err != nil {
		return nil, base.OrderError(what, err, duplicateCode)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// CloseMarketOrder places a reduce-only market order on Bybit.
// Returns ErrPositionAlreadyClosed when the position is already at zero.
func (c *Client) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("bybit close market order %s %s", side, symbol)
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	order, err := c.api.CreateOrder(symbol, "market", string(side), amount,
		ccxt.WithCreateOrderParams(orderParams(clientOrderID, true)))
	if err != nil {
		// Before the check below: Bybit types a client order ID in use as the same
		// error as a reduce-only order with nothing to reduce, and an ID in use
		// means that an earlier call of this order got through.
		if !base.IsDuplicateClientOrderID(err, duplicateCode) && isPositionAlreadyClosed(err) {
			return nil, fmt.Errorf("%s: %w: %w", what, base.ErrPositionAlreadyClosed, err)
		}
		return nil, base.OrderError(what, err, duplicateCode)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchOrder retrieves an order by its exchange-assigned ID.
func (c *Client) FetchOrder(ctx context.Context, orderID, symbol string) (*domain.ExchangeOrder, error) {
	order, err := c.api.FetchOrder(
		orderID,
		ccxt.WithFetchOrderSymbol(symbol),
		ccxt.WithFetchOrderParams(map[string]any{
			"acknowledged": true,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch order %s: %w", orderID, err)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchOrderByClientID retrieves an order by the orderLinkId it was sent with.
// It asks for open orders, and then for closed ones, because the two lists are
// different endpoints and a market order is usually in the second by the time
// anyone asks. It returns ErrOrderNotFound when neither has it.
func (c *Client) FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "bybit fetch order by client order ID " + clientOrderID
	params := func() map[string]any { return map[string]any{"orderLinkId": clientOrderID} }

	open, err := c.api.FetchOpenOrders(ccxt.WithFetchOpenOrdersSymbol(symbol), ccxt.WithFetchOpenOrdersParams(params()))
	if err != nil {
		return nil, fmt.Errorf("%s: open orders: %w", what, err)
	}
	if order, err := onlyOrder(open, clientOrderID); err != nil || order != nil {
		return order, err
	}
	closed, err := c.api.FetchClosedOrders(ccxt.WithFetchClosedOrdersSymbol(symbol), ccxt.WithFetchClosedOrdersParams(params()))
	if err != nil {
		return nil, fmt.Errorf("%s: closed orders: %w", what, err)
	}
	if order, err := onlyOrder(closed, clientOrderID); err != nil || order != nil {
		return order, err
	}
	return nil, fmt.Errorf("%s: %w", what, base.ErrOrderNotFound)
}

// onlyOrder returns the one order with this client order ID in orders, nil when
// there is none. The venue filters by the ID, so an order with another one, or a
// second order with this one, is not an answer to trust.
func onlyOrder(orders []ccxt.Order, clientOrderID string) (*domain.ExchangeOrder, error) {
	var found []ccxt.Order
	for _, o := range orders {
		if o.ClientOrderId == nil || *o.ClientOrderId == clientOrderID {
			found = append(found, o)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return ccxtutil.MapOrder(found[0], exchangeID), nil
	}
	return nil, fmt.Errorf("bybit returned %d orders for client order ID %s", len(found), clientOrderID)
}

// FetchTrades returns the account's trades from Bybit's execution list.
func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	rows, err := c.api.FetchMyTrades(base.MyTradesOptions(q, "orderId", tradesFetchLimit)...)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch trades %s: %w", q.Symbol, err)
	}
	return base.MapTrades(rows), nil
}

// FetchPosition returns the current position for a symbol, or nil if none is open.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	pos, err := c.api.FetchPosition(symbol)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch position %s: %w", symbol, err)
	}
	ep := base.MapPosition(pos)
	if ep.Contracts.IsZero() {
		return nil, nil
	}
	return ep, nil
}

// FetchPositions returns every open position of the account. Asked for no
// symbol, CCXT lists the linear contracts settled in USDT, which are the ones
// Gembo trades.
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	positions, err := c.api.FetchPositions()
	if err != nil {
		return nil, fmt.Errorf("bybit fetch positions: %w", err)
	}
	return base.OpenPositions(positions), nil
}

// FetchBalance returns account balances (single REST call, for on-demand use).
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		return nil, fmt.Errorf("bybit fetch balance: %w", err)
	}
	return base.MapBalances(balances), nil
}

// SetMarginMode sets the margin mode ("cross" or "isolated") for a symbol.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	opts := []ccxt.SetMarginModeOptions{ccxt.WithSetMarginModeSymbol(symbol)}
	if leverage > 0 {
		opts = append(opts, ccxt.WithSetMarginModeParams(map[string]any{
			"leverage": leverage,
		}))
	}
	_, err := c.api.SetMarginMode(mode, opts...)
	if err != nil {
		return fmt.Errorf("bybit set margin mode %s %s: %w", symbol, mode, err)
	}
	return nil
}

// TransferIsolatedMargin adjusts the isolated margin for a position.
// A positive amount adds margin; a negative amount removes margin.
func (c *Client) TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error {
	ccxtSide := "Buy"
	if side == domain.PositionSideShort {
		ccxtSide = "Sell"
	}
	_, err := c.api.SetMargin(symbol, amount, ccxt.WithSetMarginParams(map[string]any{
		"side": ccxtSide,
	}))
	if err != nil {
		return fmt.Errorf("bybit transfer isolated margin %s %s %.4f: %w", symbol, ccxtSide, amount, err)
	}
	return nil
}

// Positions subscribes to real-time position updates via WatchPositions WebSocket.
// Each emission is the full set of current positions on the exchange.
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("bybit: credentials required for position watching")
	}

	c.logger.Info("subscribing to position updates")
	ch := make(chan []base.ExchangePosition, 256)

	go func() {
		defer close(ch)
		backoff := ccxtutil.InitialBackoff

		for {
			if ctx.Err() != nil {
				return
			}

			positions, err := ccxtutil.WatchWithContext(ctx, func() ([]ccxt.Position, error) {
				return c.api.WatchPositions()
			})
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if ccxtutil.IsRetryable(err) {
					c.logger.Warn("watch positions error, retrying", "error", err, "backoff", backoff)
					select {
					case <-ctx.Done():
						return
					case <-time.After(backoff):
					}
					backoff = ccxtutil.NextBackoff(backoff, maxBackoff)
					continue
				}
				c.logger.Error("watch positions fatal error", "error", err)
				return
			}

			backoff = ccxtutil.InitialBackoff

			eps := make([]base.ExchangePosition, 0, len(positions))
			for _, p := range positions {
				c.logger.Debug("position update", "symbol", p.Symbol, "contracts", p.Contracts)
				eps = append(eps, *base.MapPosition(p))
			}

			select {
			case ch <- eps:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

// Balances emits periodic account balance snapshots. The polling interval is
// managed internally — callers simply read from the returned channel.
func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("bybit: credentials required for balance streaming")
	}

	ch := make(chan []base.Balance, 16)

	go func() {
		defer close(ch)

		c.fetchAndEmitBalances(ctx, ch)

		ticker := time.NewTicker(balancePollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.fetchAndEmitBalances(ctx, ch)
			}
		}
	}()

	return ch, nil
}

func (c *Client) fetchAndEmitBalances(ctx context.Context, ch chan<- []base.Balance) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		c.logger.Warn("fetch balance error", "error", err)
		return
	}
	mapped := base.MapBalances(balances)
	select {
	case ch <- mapped:
	case <-ctx.Done():
	}
}

// FundingHistory emits periodic funding payment history snapshots.
// The polling interval is managed internally.
func (c *Client) FundingHistory(ctx context.Context) (<-chan []base.FundingHistoryEntry, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("bybit: credentials required for funding history")
	}

	ch := make(chan []base.FundingHistoryEntry, 16)

	go func() {
		defer close(ch)

		c.fetchAndEmitFundingHistory(ctx, ch)

		ticker := time.NewTicker(fundingHistoryPollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.fetchAndEmitFundingHistory(ctx, ch)
			}
		}
	}()

	return ch, nil
}

func (c *Client) fetchAndEmitFundingHistory(ctx context.Context, ch chan<- []base.FundingHistoryEntry) {
	since := time.Now().UTC().Add(-48 * time.Hour)
	opts := []ccxt.FetchFundingHistoryOptions{
		ccxt.WithFetchFundingHistorySince(since.UTC().UnixMilli()),
		ccxt.WithFetchFundingHistoryLimit(fundingHistoryFetchLimit),
	}

	rows, err := ccxtutil.WatchWithContext(ctx, func() ([]ccxt.FundingHistory, error) {
		return c.api.FetchFundingHistory(opts...)
	})
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("fetch funding history error", "error", err)
		}
		return
	}

	out := base.MapFundingHistory(rows)
	if len(out) == 0 {
		return
	}

	select {
	case ch <- out:
	case <-ctx.Done():
	}
}
