package aster

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	tradesFetchLimit = int64(1000) // the most one page holds
	// forceOrdersLimit is the most rows Aster's force order list returns for one
	// request.
	forceOrdersLimit = 100

	// duplicateCode is the code in which a venue of Binance's design refuses an
	// order whose client order ID is in use. Aster's documentation lists none.
	duplicateCode = "-4116"
)

var (
	_ base.PrivateExchange        = (*Client)(nil)
	_ base.PositionStreamReporter = (*Client)(nil)
)

// reduceOnlyRejected is Aster's code for a reduce-only order with nothing to
// reduce, -2022 "ReduceOnly Order is rejected", and noChange the codes for a
// margin mode or position side that is already set.
var (
	reduceOnlyRejected = regexp.MustCompile(`"code":\s*-2022\b`)
	noChange           = regexp.MustCompile(`"code":\s*-40(46|59)\b`)
)

// isPositionAlreadyClosed checks whether a CCXT error says that a reduce-only
// order was rejected because the position is already at zero.
func isPositionAlreadyClosed(err error) bool {
	var ccxtErr *ccxt.Error
	return errors.As(err, &ccxtErr) && reduceOnlyRejected.MatchString(ccxtErr.Message)
}

// isNoChange checks for Aster's refusal to change a setting to what it is.
func isNoChange(err error) bool {
	var ccxtErr *ccxt.Error
	return errors.As(err, &ccxtErr) && (ccxtErr.Type == "NoChange" || noChange.MatchString(ccxtErr.Message))
}

func isAuthOrPermissionError(err error) bool {
	var ccxtErr *ccxt.Error
	return errors.As(err, &ccxtErr) &&
		(ccxtErr.Type == "AuthenticationError" || ccxtErr.Type == "PermissionDenied")
}

// HasCredentials returns true if a usable credential is configured.
func (c *Client) HasCredentials() bool { return c.agent != "" }

// orderParams are the CCXT params of a market order. CCXT sends "clientOrderId"
// as `newClientOrderId`. Aster answers with an acknowledgement, which states no
// fill, unless asked for the result.
func orderParams(clientOrderID string, reduceOnly bool) map[string]any {
	params := map[string]any{"clientOrderId": clientOrderID, "newOrderRespType": "RESULT"}
	if reduceOnly {
		params["reduceOnly"] = "true"
	}
	return params
}

// CreateMarketOrder places a market order on Aster. A call that fails with
// neither ErrOrderRejected nor ErrDuplicateClientOrderID may still have placed
// the order: see FetchOrderByClientID.
func (c *Client) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("aster create market order %s %s", side, symbol)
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

// CloseMarketOrder places a reduce-only market order on Aster.
// Returns ErrPositionAlreadyClosed when the position is already at zero.
func (c *Client) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("aster close market order %s %s", side, symbol)
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	order, err := c.api.CreateOrder(symbol, "market", string(side), amount,
		ccxt.WithCreateOrderParams(orderParams(clientOrderID, true)))
	if err != nil {
		// An ID in use means that an earlier call of this order got through,
		// whatever else the reply says.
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
		return nil, fmt.Errorf("aster fetch order %s: %w", orderID, err)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchOrderByClientID retrieves an order by the newClientOrderId it was sent
// with. It returns ErrOrderNotFound when the venue says it has none. Aster stops
// listing an order that was cancelled or expired with nothing filled after seven
// days.
func (c *Client) FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "aster fetch order by client order ID " + clientOrderID
	// CCXT sends "clientOrderId" as origClientOrderId and leaves the order ID out.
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

// FetchTrades returns the account's trades from Aster's futures trade list, which
// covers at most seven days.
func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	rows, err := c.api.FetchMyTrades(base.MyTradesOptions(q, "orderId", tradesFetchLimit)...)
	if err != nil {
		return nil, fmt.Errorf("aster fetch trades %s: %w", q.Symbol, err)
	}
	trades := base.MapTrades(rows)
	// The trade list does not tell the venue's own orders from the account's.
	if q.OrderID == "" && len(trades) > 0 {
		forced, err := c.forcedOrders(q)
		if err != nil {
			return nil, fmt.Errorf("aster fetch trades %s: %w", q.Symbol, err)
		}
		for i := range trades {
			trades[i].Forced = forced[trades[i].OrderID]
		}
	}
	return trades, nil
}

// forcedOrders are the orders Aster made itself on a symbol since a time, by
// order ID (GET /fapi/v3/forceOrders, one request for each kind).
func (c *Client) forcedOrders(q base.TradeQuery) (map[string]domain.ForcedClose, error) {
	id, err := c.marketID(q.Symbol)
	if err != nil {
		return nil, err
	}
	out := map[string]domain.ForcedClose{}
	for _, kind := range []struct {
		autoCloseType string
		forced        domain.ForcedClose
	}{{"LIQUIDATION", domain.ForcedLiquidation}, {"ADL", domain.ForcedADL}} {
		params := map[string]any{"symbol": id, "autoCloseType": kind.autoCloseType, "limit": forceOrdersLimit}
		if !q.Since.IsZero() {
			params["startTime"] = q.Since.UnixMilli()
		}
		res := <-c.api.FapiPrivateGetV3ForceOrders(params)
		rows, err := rowsOf(res.Raw, res.Err)
		if err != nil {
			return nil, fmt.Errorf("fetch %s force orders: %w", kind.autoCloseType, err)
		}
		for _, row := range rows {
			if orderID := base.InfoString(row, "orderId"); orderID != "" {
				out[orderID] = kind.forced
			}
		}
	}
	return out, nil
}

// rowsOf is the rows of a reply that is a list of objects. CCXT reads any other
// reply to such a call as an empty list, which would say that there is nothing
// there, so the reply itself is checked.
func rowsOf(raw any, err error) ([]map[string]any, error) {
	if err != nil {
		return nil, err
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errors.New("the reply is not a list")
	}
	rows := make([]map[string]any, 0, len(list))
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("the reply is not a list of objects")
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// marketID is Aster's id of a unified symbol, with the markets loaded first.
func (c *Client) marketID(symbol string) (string, error) {
	// Before CCXT loads them itself: the position stream and the other reads are
	// loading the same markets (issue #42).
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return "", err
	}
	return ccxtutil.MarketID(c.api, symbol)
}

// FetchPosition returns the current position for a symbol, or nil if none is open.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	id, err := c.marketID(symbol)
	if err != nil {
		return nil, fmt.Errorf("aster fetch position %s: %w", symbol, err)
	}
	positions, err := c.positionList(map[string]any{"symbol": id})
	if err != nil {
		return nil, fmt.Errorf("aster fetch position %s: %w", symbol, err)
	}
	ep, err := base.SinglePosition(positions)
	if err != nil {
		return nil, fmt.Errorf("aster fetch position %s: %w", symbol, err)
	}
	return ep, nil
}

// FetchPositions returns every open position of the account.
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, fmt.Errorf("aster fetch positions: %w", err)
	}
	positions, err := c.positionList(map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("aster fetch positions: %w", err)
	}
	return base.OpenPositions(positions), nil
}

// positionList reads GET /fapi/v3/positionRisk and parses it as CCXT does. CCXT's
// own FetchPositions would read a reply that is not a list as a flat account.
// The markets must have been loaded.
func (c *Client) positionList(params map[string]any) ([]ccxt.Position, error) {
	// The maintenance margin is worked out from the venue's leverage brackets,
	// which CCXT reads once.
	if res := <-c.api.LoadLeverageBracketsAsync(false); res.Err != nil {
		return nil, fmt.Errorf("leverage brackets: %w", res.Err)
	}
	res := <-c.api.FapiPrivateGetV3PositionRisk(params)
	rows, err := rowsOf(res.Raw, res.Err)
	if err != nil {
		return nil, err
	}
	positions := make([]ccxt.Position, 0, len(rows))
	for _, row := range rows {
		amount, err := decimal.NewFromString(base.InfoString(row, "positionAmt"))
		if err != nil {
			return nil, errors.New("a position states no amount")
		}
		// A symbol that is flat is listed too.
		if amount.IsZero() {
			continue
		}
		position, err := parsePosition(c.api.ParsePositionRisk, row)
		if err != nil {
			return nil, err
		}
		// Where Aster states no liquidation price ("0"), CCXT works out one of its
		// own from the margin. That is an estimate and not the venue's, so it goes.
		if stated, ok := base.InfoDecimal(row, "liquidationPrice"); ok && stated.IsZero() {
			position.LiquidationPrice = nil
		}
		positions = append(positions, position)
	}
	return positions, nil
}

// parsePosition is CCXT's parser with a panic of its turned into an error: a
// position it cannot read must not be left out of the list.
func parsePosition(parse func(any, ...any) any, row map[string]any) (p ccxt.Position, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("position of %s: %v", base.InfoString(row, "symbol"), r)
		}
	}()
	return ccxt.NewPosition(parse(row)), nil
}

// FetchBalance returns account balances (single REST call, for on-demand use).
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		return nil, fmt.Errorf("aster fetch balance: %w", err)
	}
	return base.MapBalances(balances), nil
}

// SetMarginMode sets the margin mode ("cross" or "isolated") for a symbol, and
// then its leverage, which Aster takes in a request of its own.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	_, err := c.api.SetMarginMode(mode, ccxt.WithSetMarginModeSymbol(symbol))
	if err != nil && !isNoChange(err) {
		return fmt.Errorf("aster set margin mode %s %s: %w", symbol, mode, err)
	}
	if leverage > 0 {
		if _, err := c.api.SetLeverage(int64(leverage), ccxt.WithSetLeverageSymbol(symbol)); err != nil {
			return fmt.Errorf("aster set leverage %s %d: %w", symbol, leverage, err)
		}
	}
	return nil
}

// TransferIsolatedMargin adjusts the isolated margin for a position.
// A positive amount adds margin; a negative amount removes margin.
func (c *Client) TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error {
	what := fmt.Sprintf("aster transfer isolated margin %s %.4f", symbol, amount)
	id, err := c.marketID(symbol)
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
	res := <-c.api.FapiPrivatePostV3PositionMargin(map[string]any{
		"symbol": id,
		"amount": margin.Abs().Truncate(8).String(),
		"type":   direction,
	})
	if res.Err != nil {
		return fmt.Errorf("%s: %w", what, res.Err)
	}
	return nil
}
