package bybit

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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

// isLeverageNotModified checks for Bybit's refusal to set the leverage a symbol
// already has (retCode 110043).
func isLeverageNotModified(err error) bool {
	ccxtErr, ok := err.(*ccxt.Error)
	return ok && strings.Contains(ccxtErr.Message, "\"retCode\":110043")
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

// forcedExecTypes are the execution types of the trades that Bybit makes itself
// and CCXT does not ask for: it sends execType=Trade unless told otherwise, which
// leaves out a takeover liquidation (BustTrade) and an auto-deleveraging
// (AdlTrade).
var forcedExecTypes = []string{"BustTrade", "AdlTrade"}

// FetchTrades returns the account's trades from Bybit's execution list. Asked
// for every trade of the symbol, it reads the venue's own executions too, a
// request for each type, and says which trades the venue made.
func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	rows, err := c.api.FetchMyTrades(base.MyTradesOptions(q, "orderId", tradesFetchLimit)...)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch trades %s: %w", q.Symbol, err)
	}
	if q.OrderID != "" {
		return base.MapTrades(rows), nil
	}
	for _, execType := range forcedExecTypes {
		more, err := c.api.FetchMyTrades(append(base.MyTradesOptions(q, "orderId", tradesFetchLimit),
			ccxt.WithFetchMyTradesParams(map[string]any{"execType": execType}))...)
		if err != nil {
			return nil, fmt.Errorf("bybit fetch trades %s of type %s: %w", q.Symbol, execType, err)
		}
		rows = append(rows, more...)
	}
	trades := base.MapTrades(rows)
	slices.SortStableFunc(trades, func(a, b base.Trade) int { return a.Timestamp.Compare(b.Timestamp) })
	for i := range trades {
		trades[i].Forced = forcedClose(trades[i].Raw)
	}
	return trades, nil
}

// forcedClose reads from an execution whether Bybit made its order itself. A
// takeover and an auto-deleveraging have an execution type of their own; a
// liquidation in steps is a plain trade whose order was created by it.
func forcedClose(raw json.RawMessage) domain.ForcedClose {
	var row struct {
		ExecType   string `json:"execType"`
		CreateType string `json:"createType"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return ""
	}
	switch {
	case row.ExecType == "AdlTrade" || row.CreateType == "CreateByAdl_PassThrough":
		return domain.ForcedADL
	case row.ExecType == "BustTrade" || row.CreateType == "CreateByLiq" || row.CreateType == "CreateByTakeOver_PassThrough":
		return domain.ForcedLiquidation
	}
	return ""
}

// FetchPosition returns the current position for a symbol, or nil if none is open.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	pos, err := c.api.FetchPosition(symbol)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch position %s: %w", symbol, err)
	}
	ep := base.MapPosition(c.withMarginMode([]ccxt.Position{pos})[0])
	if ep.Contracts.IsZero() {
		return nil, nil
	}
	return ep, nil
}

// FetchPositions returns every open position of the account. Asked for no
// symbol, CCXT lists the linear contracts settled in USDT, which are the ones
// Gembo trades.
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	// Before CCXT loads them itself: the position stream and the other reads are
	// loading the same markets (issue #42).
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, fmt.Errorf("bybit fetch positions: %w", err)
	}
	positions, err := c.api.FetchPositions()
	if err != nil {
		return nil, fmt.Errorf("bybit fetch positions: %w", err)
	}
	return base.OpenPositions(c.withMarginMode(positions)), nil
}

// FetchBalance returns account balances (single REST call, for on-demand use).
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		return nil, fmt.Errorf("bybit fetch balance: %w", err)
	}
	return base.MapBalances(balances), nil
}

// SetMarginMode sets the margin mode ("cross" or "isolated"), and then the
// symbol's leverage. On a unified account the mode is the whole account's, and
// its request takes no leverage.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	opts := []ccxt.SetMarginModeOptions{ccxt.WithSetMarginModeSymbol(symbol)}
	if leverage > 0 {
		opts = append(opts, ccxt.WithSetMarginModeParams(map[string]any{
			"leverage": leverage,
		}))
	}
	// Whatever happens next, what is known of the account's mode is out of date.
	defer c.margin.forget()
	_, err := c.api.SetMarginMode(mode, opts...)
	if err != nil {
		return fmt.Errorf("bybit set margin mode %s %s: %w", symbol, mode, err)
	}
	if leverage > 0 {
		_, err := c.api.SetLeverage(int64(leverage), ccxt.WithSetLeverageSymbol(symbol))
		if err != nil && !isLeverageNotModified(err) {
			return fmt.Errorf("bybit set leverage %s %d: %w", symbol, leverage, err)
		}
	}
	return nil
}

// TransferIsolatedMargin adjusts the isolated margin for a position.
// A positive amount adds margin; a negative amount removes margin.
func (c *Client) TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error {
	what := fmt.Sprintf("bybit transfer isolated margin %s %s %.4f", symbol, side, amount)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return fmt.Errorf("%s: %w: %w", what, base.ErrNotSent, err)
	}
	id, err := ccxtutil.MarketID(c.api, symbol)
	if err != nil {
		return fmt.Errorf("%s: %w: %w", what, base.ErrNotSent, err)
	}
	// CCXT has no method of its own for this on Bybit. A negative margin removes
	// it, and position index 0 is the one position of one-way mode, which is all
	// Gembo trades, so side is not sent.
	res := <-c.api.PrivatePostV5PositionAddMargin(map[string]any{
		"category":    "linear",
		"symbol":      id,
		"margin":      decimal.NewFromFloat(amount).Truncate(4).String(),
		"positionIdx": 0,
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
		return nil, fmt.Errorf("bybit: credentials required for position watching")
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

// fetchFundingHistory is one read of the funding paid and received over the last
// 48 hours.
func (c *Client) fetchFundingHistory(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	since := time.Now().UTC().Add(-48 * time.Hour)
	opts := []ccxt.FetchFundingHistoryOptions{
		ccxt.WithFetchFundingHistorySince(since.UTC().UnixMilli()),
		ccxt.WithFetchFundingHistoryLimit(fundingHistoryFetchLimit),
	}

	rows, err := ccxtutil.WatchWithContext(ctx, func() ([]ccxt.FundingHistory, error) {
		return c.api.FetchFundingHistory(opts...)
	})
	if err != nil {
		return nil, err
	}
	return base.MapFundingHistory(rows), nil
}

func (c *Client) fetchAndEmitFundingHistory(ctx context.Context, ch chan<- []base.FundingHistoryEntry) {
	out, err := c.fetchFundingHistory(ctx)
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
