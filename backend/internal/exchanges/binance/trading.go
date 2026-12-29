package binance

import (
	"context"
	"fmt"
	"strings"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/positionstream"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	balancePollInterval        = 15 * time.Second
	fundingHistoryPollInterval = 2 * time.Minute
	fundingHistoryFetchLimit   = int64(200)
	tradesFetchLimit           = int64(1000) // the most one page holds
)

// isPositionAlreadyClosed checks whether a CCXT error from Binance indicates
// that a reduce-only order was rejected because the position is already at zero:
// code -2022, "ReduceOnly Order is rejected", which CCXT types as a plain
// ExchangeError. Its InvalidOrder is not that: it is what a size or price filter
// answers, with the position still open.
func isPositionAlreadyClosed(err error) bool {
	ccxtErr, ok := err.(*ccxt.Error)
	if !ok {
		return false
	}
	return strings.Contains(ccxtErr.Message, "\"code\":-2022")
}

// isMarginModeAlreadySet checks for Binance's refusal to change a symbol to the
// margin mode it is already in (code -4046).
func isMarginModeAlreadySet(err error) bool {
	ccxtErr, ok := err.(*ccxt.Error)
	return ok && ccxtErr.Type == "MarginModeAlreadySet"
}

func isAuthOrPermissionError(err error) bool {
	ccxtErr, ok := err.(*ccxt.Error)
	if !ok {
		return false
	}
	if ccxtErr.Type == "AuthenticationError" {
		return true
	}
	return strings.Contains(ccxtErr.Message, "\"code\":-2015")
}

// HasCredentials returns true if API credentials are configured.
func (c *Client) HasCredentials() bool {
	return c.apiKey != "" && c.secret != ""
}

// duplicateCode is the code in which Binance refuses an order whose client
// order ID is in use: code -4116, "ClientOrderId is duplicated".
const duplicateCode = "-4116"

// orderParams are the CCXT params of a market order. CCXT sends "clientOrderId"
// as `newClientOrderId`.
func orderParams(clientOrderID string, reduceOnly bool) map[string]any {
	params := map[string]any{"clientOrderId": clientOrderID}
	if reduceOnly {
		params["reduceOnly"] = true
	}
	return params
}

// CreateMarketOrder places a market order on Binance. A call that fails with
// neither ErrOrderRejected nor ErrDuplicateClientOrderID may still have placed
// the order: see FetchOrderByClientID.
func (c *Client) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("binance create market order %s %s", side, symbol)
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

// CloseMarketOrder places a reduce-only market order on Binance.
// Returns ErrPositionAlreadyClosed when the position is already at zero.
func (c *Client) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("binance close market order %s %s", side, symbol)
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	order, err := c.api.CreateOrder(symbol, "market", string(side), amount,
		ccxt.WithCreateOrderParams(orderParams(clientOrderID, true)))
	if err != nil {
		// Before the check below: Binance types a client order ID in use as the same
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
	order, err := c.api.FetchOrder(orderID, ccxt.WithFetchOrderSymbol(symbol))
	if err != nil {
		return nil, fmt.Errorf("binance fetch order %s: %w", orderID, err)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchOrderByClientID retrieves an order by the newClientOrderId it was sent with.
// It returns ErrOrderNotFound when the venue says it has none.
func (c *Client) FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "binance fetch order by client order ID " + clientOrderID
	// CCXT sends "clientOrderId" as newClientOrderId and leaves the order ID out.
	order, err := c.api.FetchOrder("", ccxt.WithFetchOrderSymbol(symbol),
		ccxt.WithFetchOrderParams(map[string]any{"clientOrderId": clientOrderID}))
	if err != nil {
		if base.IsOrderNotFound(err) {
			return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderNotFound, err)
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchTrades returns the account's trades from Binance's futures trade list.
// Not CCXT's FetchOrderTrades, which Binance supports for spot only.
func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	rows, err := c.api.FetchMyTrades(base.MyTradesOptions(q, "orderId", tradesFetchLimit)...)
	if err != nil {
		return nil, fmt.Errorf("binance fetch trades %s: %w", q.Symbol, err)
	}
	trades := base.MapTrades(rows)
	for i := range trades {
		// Binance's documentation shows a futures commission with either sign,
		// and CCXT passes it through. A taker always pays, and market orders are
		// taker fills, so that sign is not trusted (issue #73 checks it).
		if trades[i].Liquidity != "maker" {
			trades[i].FeeCost = trades[i].FeeCost.Abs()
		}
	}
	// The trade list does not tell the venue's own orders from the account's.
	if q.OrderID == "" && len(trades) > 0 {
		forced, err := c.forcedOrders(q)
		if err != nil {
			return nil, fmt.Errorf("binance fetch trades %s: %w", q.Symbol, err)
		}
		for i := range trades {
			trades[i].Forced = forced[trades[i].OrderID]
		}
	}
	return trades, nil
}

// forceOrdersLimit is the most rows Binance's force order list returns for one
// request.
const forceOrdersLimit = int64(100)

// forcedOrders are the orders Binance made itself on a symbol since a time, by
// order ID (GET /fapi/v1/forceOrders, one request for each kind: CCXT asks for
// liquidations unless told otherwise).
func (c *Client) forcedOrders(q base.TradeQuery) (map[string]domain.ForcedClose, error) {
	out := map[string]domain.ForcedClose{}
	for _, kind := range []struct {
		autoCloseType string
		forced        domain.ForcedClose
	}{{"LIQUIDATION", domain.ForcedLiquidation}, {"ADL", domain.ForcedADL}} {
		opts := []ccxt.FetchMyLiquidationsOptions{
			ccxt.WithFetchMyLiquidationsSymbol(q.Symbol),
			ccxt.WithFetchMyLiquidationsLimit(forceOrdersLimit),
			ccxt.WithFetchMyLiquidationsParams(map[string]any{"autoCloseType": kind.autoCloseType}),
		}
		if !q.Since.IsZero() {
			opts = append(opts, ccxt.WithFetchMyLiquidationsSince(q.Since.UnixMilli()))
		}
		rows, err := c.api.FetchMyLiquidations(opts...)
		if err != nil {
			return nil, fmt.Errorf("fetch %s force orders: %w", kind.autoCloseType, err)
		}
		for _, row := range rows {
			if id := base.InfoString(row.Info, "orderId"); id != "" {
				out[id] = kind.forced
			}
		}
	}
	return out, nil
}

// FetchPosition returns the current position for a symbol, or nil if none is open.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	// Not CCXT's FetchPosition, which Binance supports for options only.
	positions, err := c.api.FetchPositions(ccxt.WithFetchPositionsSymbols([]string{symbol}))
	if err != nil {
		return nil, fmt.Errorf("binance fetch position %s: %w", symbol, err)
	}
	ep, err := base.SinglePosition(positions)
	if err != nil {
		return nil, fmt.Errorf("binance fetch position %s: %w", symbol, err)
	}
	return ep, nil
}

// FetchPositions returns every open position of the account.
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	// Before CCXT loads them itself: the position stream and the other reads are
	// loading the same markets (issue #42).
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, fmt.Errorf("binance fetch positions: %w", err)
	}
	positions, err := c.api.FetchPositions()
	if err != nil {
		return nil, fmt.Errorf("binance fetch positions: %w", err)
	}
	return base.OpenPositions(positions), nil
}

// FetchBalance returns account balances (single REST call, for on-demand use).
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		return nil, fmt.Errorf("binance fetch balance: %w", err)
	}
	return base.MapBalances(balances), nil
}

// SetMarginMode sets the margin mode ("cross" or "isolated") for a symbol, and
// then its leverage, which Binance takes in a request of its own.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	_, err := c.api.SetMarginMode(mode, ccxt.WithSetMarginModeSymbol(symbol))
	if err != nil && !isMarginModeAlreadySet(err) {
		return fmt.Errorf("binance set margin mode %s %s: %w", symbol, mode, err)
	}
	if leverage > 0 {
		if _, err := c.api.SetLeverage(int64(leverage), ccxt.WithSetLeverageSymbol(symbol)); err != nil {
			return fmt.Errorf("binance set leverage %s %d: %w", symbol, leverage, err)
		}
	}
	return nil
}

// TransferIsolatedMargin adjusts the isolated margin for a position.
// A positive amount adds margin; a negative amount removes margin.
func (c *Client) TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error {
	what := fmt.Sprintf("binance transfer isolated margin %s %.4f", symbol, amount)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return fmt.Errorf("%s: %w: %w", what, base.ErrNotSent, err)
	}
	id, err := ccxtutil.MarketID(c.api, symbol)
	if err != nil {
		return fmt.Errorf("%s: %w: %w", what, base.ErrNotSent, err)
	}
	// Not CCXT's AddMargin and ReduceMargin, which round the margin, an amount of
	// USDT, to the contract's amount step.
	margin := decimal.NewFromFloat(amount)
	direction := 1 // add
	if margin.IsNegative() {
		direction = 2 // reduce
	}
	res := <-c.api.FapiPrivatePostPositionMargin(map[string]any{
		"symbol": id,
		"amount": margin.Abs().Truncate(8).String(),
		"type":   direction,
	})
	if res.Err != nil {
		return fmt.Errorf("%s: %w", what, res.Err)
	}
	return nil
}

// Positions subscribes to real-time position updates via WatchPositions, under
// wsfeed (issue #68): each session is a fresh CCXT instance, and one that fails
// or goes quiet is replaced, never reconnected. Each emission is the full set of
// positions the venue's stream reports, which is not always all of them (see
// positionstream), so the stream alone does not say what the account holds:
// internal/pkg/positionfeed reads them over REST as well.
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("binance: credentials required for position watching")
	}

	c.logger.Info("subscribing to position updates")
	ch := make(chan []base.ExchangePosition, 256)

	go func() {
		defer close(ch)
		if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
			return
		}
		positionstream.Run(ctx, c.logger.With("stream", positionstream.Name), c.wsTiming, &c.positionStats, c.openPositionSession, ch)
	}()

	return ch, nil
}

// openPositionSession is a session of the position stream on a fresh CCXT
// instance. The markets must have been loaded.
func (c *Client) openPositionSession() positionstream.Source {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	return positionstream.Source{
		API:   &api.BaseExchange,
		Watch: func() ([]ccxt.Position, error) { return api.WatchPositions() },
	}
}

// PositionStream says what the sessions of the position stream have done.
func (c *Client) PositionStream() wsfeed.Snapshot { return c.positionStats.Snapshot() }

// Balances emits periodic account balance snapshots. The polling interval is
// managed internally — callers simply read from the returned channel.
func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("binance: credentials required for balance streaming")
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
		if isAuthOrPermissionError(err) {
			c.logger.Debug("binance balance unavailable due to auth/permissions", "error", err)
			return
		}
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
		return nil, fmt.Errorf("binance: credentials required for funding history")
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

// fetchFundingHistory is one read of the funding paid and received over the last
// 48 hours. The error is CCXT's own, unwrapped: isAuthOrPermissionError reads it.
func (c *Client) fetchFundingHistory(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	since := time.Now().UTC().Add(-48 * time.Hour)
	opts := []ccxt.FetchFundingHistoryOptions{
		ccxt.WithFetchFundingHistorySince(since.UTC().UnixMilli()),
		ccxt.WithFetchFundingHistoryLimit(fundingHistoryFetchLimit),
	}

	rows, err := fetchFundingHistoryWithContext(ctx, func() ([]ccxt.FundingHistory, error) {
		return c.api.FetchFundingHistory(opts...)
	})
	if err != nil {
		return nil, err
	}
	return base.MapFundingHistory(rows), nil
}

func (c *Client) fetchAndEmitFundingHistory(ctx context.Context, ch chan<- []base.FundingHistoryEntry) {
	out, err := c.fetchFundingHistory(ctx)
	if isAuthOrPermissionError(err) {
		c.logger.Debug("binance funding history unavailable due to auth/permissions", "error", err)
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("fetch funding history error", "error", err)
		}
		return
	}
	if len(out) == 0 {
		return
	}

	select {
	case ch <- out:
	case <-ctx.Done():
	}
}

func fetchFundingHistoryWithContext(
	ctx context.Context,
	fn func() ([]ccxt.FundingHistory, error),
) (_ []ccxt.FundingHistory, returnedErr error) {
	type result struct {
		rows []ccxt.FundingHistory
		err  error
	}
	ch := make(chan result, 1)

	go func() {
		rows, err := fn()
		ch <- result{rows: rows, err: err}
	}()

	select {
	case res := <-ch:
		return res.rows, res.err
	case <-ctx.Done():
		go func() { <-ch }()
		return nil, fmt.Errorf("fetch funding history cancelled: %w", ctx.Err())
	}
}
