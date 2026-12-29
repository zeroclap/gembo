package whitebit

// Orders and margin (issue #337, Phase 2).
//
// A close is sent with reduceOnly. WhiteBIT documents that such an order can only
// shrink or close a position: it takes no more than the position holds, and
// refuses one with nothing to reduce (code 116). A close can therefore not open
// the opposite position.
//
// A client order ID is unique at WhiteBIT only among the orders that are still
// open, so the venue does not refuse a second send of a filled order's ID. A
// finished order is found by its ID in the order history, which WhiteBIT writes
// behind the fill with no stated limit. A lookup that finds nothing therefore
// proves nothing, and FetchOrderByClientID never says that an order does not
// exist: position-manager then sends nothing again on this venue and leaves such
// an order unknown, for the operator to settle.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	marginModeCross = "cross"

	// codeNothingToReduce is WhiteBIT's code for a reduce-only order with no
	// position to reduce, or on the position's own side.
	codeNothingToReduce = 116
	// codeClientOrderID is its code for a client order ID it would not take.
	codeClientOrderID = 36

	// finalRepliesKept is how many replies to finished orders are kept, for a
	// read of one of them that comes before the venue's history has it.
	finalRepliesKept = 128

	// The statuses of a reply to an order.
	statusFilled   = "FILLED"
	statusCanceled = "CANCELED"

	// Gembo's statuses of an order (CCXT's words).
	orderOpen     = "open"
	orderClosed   = "closed"
	orderCanceled = "canceled"
)

// leverages are the values WhiteBIT's one leverage setting takes.
var leverages = []int{1, 2, 3, 5, 10, 20, 50, 100}

var (
	_ base.PrivateExchange        = (*Client)(nil)
	_ base.PositionStreamReporter = (*Client)(nil)
)

// errNotListed is a lookup that found no order, which does not say that there is
// none.
var errNotListed = errors.New("the venue lists no such order, which does not prove that it accepted none")

// HasCredentials returns true if an API key and secret are configured.
func (c *Client) HasCredentials() bool { return c.private.key != "" && c.private.secret != "" }

// marketID is WhiteBIT's name of a perpetual, BTC_PERP for BTC/USDT:USDT, with
// the markets loaded first.
func (c *Client) marketID(symbol string) (string, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return "", err
	}
	id := c.markets.ID(symbol)
	if id == "" || !isPerpetual(id) {
		return "", fmt.Errorf("%s is no perpetual of WhiteBIT", symbol)
	}
	return id, nil
}

const perpetualSuffix = "_PERP"

// isPerpetual reports whether a market name is a perpetual's.
func isPerpetual(market string) bool { return strings.HasSuffix(market, perpetualSuffix) }

// symbolOf is the unified symbol of a perpetual by the venue's name for it. A
// market the list read at start does not hold, one listed since, is named as
// every USDT perpetual is: what the account holds or traded in it is not left
// out.
func (c *Client) symbolOf(market string) string {
	// CCXT answers for an ID it does not know with the ID itself.
	if m := c.api.SafeMarket(market, nil, "", swapType); m != nil {
		if symbol, _ := m["symbol"].(string); strings.Contains(symbol, ":") {
			return symbol
		}
	}
	return ccxtutil.PerpetualSymbol(exchangeID, strings.TrimSuffix(market, perpetualSuffix))
}

// orderError says what a failed order call tells about the order.
func orderError(what string, err error, reduceOnly bool) error {
	var reply *apiError
	if errors.As(err, &reply) && reply.stated && reply.status < 500 {
		// An ID the venue would not take may be one in use, which says that an
		// earlier call got through.
		if reply.code == codeClientOrderID || len(reply.fields["clientOrderId"]) > 0 {
			return fmt.Errorf("%s: %w: %w", what, base.ErrDuplicateClientOrderID, err)
		}
		if reduceOnly && reply.code == codeNothingToReduce {
			return fmt.Errorf("%s: %w: %w", what, base.ErrPositionAlreadyClosed, err)
		}
	}
	if refused(err) {
		return fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// CreateMarketOrder places a market order on WhiteBIT. A call that fails with
// neither ErrOrderRejected nor ErrDuplicateClientOrderID may still have placed
// the order.
func (c *Client) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("whitebit create market order %s %s", side, symbol)
	return c.marketOrder(ctx, what, symbol, side, amount, clientOrderID, false)
}

// CloseMarketOrder places a reduce-only market order on WhiteBIT.
// Returns ErrPositionAlreadyClosed when there is nothing to reduce.
func (c *Client) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("whitebit close market order %s %s", side, symbol)
	return c.marketOrder(ctx, what, symbol, side, amount, clientOrderID, true)
}

func (c *Client) marketOrder(
	ctx context.Context,
	what, symbol string,
	side domain.OrderSide,
	amount float64,
	clientOrderID string,
	reduceOnly bool,
) (*domain.ExchangeOrder, error) {
	// Until the request is made, a failure says that nothing was sent.
	notMade := func(err error) (*domain.ExchangeOrder, error) {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return notMade(err)
	}
	if side != domain.OrderSideBuy && side != domain.OrderSideSell {
		return notMade(fmt.Errorf("unknown side %q", side))
	}
	if !(amount > 0) || math.IsInf(amount, 0) {
		return notMade(fmt.Errorf("amount %v is not a size", amount))
	}
	market, err := c.marketID(symbol)
	if err != nil {
		return notMade(err)
	}
	params := map[string]any{
		"market":        market,
		"side":          string(side),
		"amount":        decimal.NewFromFloat(amount).String(),
		"clientOrderId": clientOrderID,
	}
	if reduceOnly {
		params["reduceOnly"] = true
	}

	// An order on its way is not called off by a shutdown: that would leave its
	// result unknown, which on this venue no lookup settles for certain.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), privateTimeout)
	defer cancel()
	row, err := c.private.object(sendCtx, pathMarketOrder, params)
	if err != nil {
		return nil, orderError(what, err, reduceOnly)
	}
	order, err := orderOf(row, symbol)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if stated := base.InfoString(row, "market"); stated != market {
		return nil, fmt.Errorf("%s: %w: the reply is of market %q", what, errUnreadable, stated)
	}
	if order.ClientOrderID != clientOrderID {
		return nil, fmt.Errorf("%s: %w: the reply is of another client order ID", what, errUnreadable)
	}
	if order.Side != side {
		return nil, fmt.Errorf("%s: %w: the reply is of another side", what, errUnreadable)
	}
	order.RequestedQty, _ = base.InfoDecimal(row, "amount")
	if reduceOnly && row["reduceOnly"] != true {
		c.logger.Error("the venue did not mark a close as reduce-only", "symbol", symbol,
			"order_id", order.ExchangeOrderID, "client_order_id", clientOrderID)
	}

	switch status := base.InfoString(row, "status"); status {
	case statusFilled, statusCanceled:
		order.Status = finishedStatus(order)
		c.keepFinal(*order)
	default:
		// A part is filled and the rest may still be working: the caller asks
		// again.
		order.Status = orderOpen
	}
	return order, nil
}

// finishedStatus is the status of an order that will change no more.
func finishedStatus(o *domain.ExchangeOrder) string {
	if o.FilledQty.IsPositive() {
		return orderClosed
	}
	return orderCanceled
}

// orderOf reads what a reply to an order, a row of the open orders and a row of
// the order history have alike. The status is the caller's to set, and so is the
// requested size, which the history states in money for some buys.
func orderOf(row map[string]any, symbol string) (*domain.ExchangeOrder, error) {
	id := base.FirstNonEmpty(base.InfoString(row, "orderId"), base.InfoString(row, "id"))
	if id == "" || id == "0" {
		return nil, fmt.Errorf("%w: an order with no ID", errUnreadable)
	}
	filled, filledOK := base.InfoDecimal(row, "dealStock")
	cost, costOK := base.InfoDecimal(row, "dealMoney")
	fee, feeOK := base.InfoDecimal(row, "dealFee")
	if !filledOK || !costOK || !feeOK || filled.IsNegative() || cost.IsNegative() {
		return nil, fmt.Errorf("%w: order %s states no fill that can be read", errUnreadable, id)
	}
	side := domain.OrderSide(base.InfoString(row, "side"))
	if side != domain.OrderSideBuy && side != domain.OrderSideSell {
		return nil, fmt.Errorf("%w: order %s has no side", errUnreadable, id)
	}
	order := &domain.ExchangeOrder{
		ExchangeID:      exchangeID,
		ExchangeOrderID: id,
		ClientOrderID:   base.InfoString(row, "clientOrderId"),
		Symbol:          symbol,
		Side:            side,
		FilledQty:       filled,
		Cost:            cost,
		FeeCost:         fee,
		RawResponse:     base.RawInfo(row),
	}
	if filled.IsPositive() {
		order.AveragePrice = cost.Div(filled)
	}
	return order, nil
}

// keepFinal keeps the reply to a finished order.
func (c *Client) keepFinal(o domain.ExchangeOrder) {
	c.finalMu.Lock()
	defer c.finalMu.Unlock()
	if c.final == nil {
		c.final = map[string]domain.ExchangeOrder{}
	}
	if len(c.finalIDs) >= finalRepliesKept {
		delete(c.final, c.finalIDs[0])
		c.finalIDs = c.finalIDs[1:]
	}
	c.final[o.ExchangeOrderID] = o
	c.finalIDs = append(c.finalIDs, o.ExchangeOrderID)
}

func (c *Client) finalReply(orderID, symbol string) (*domain.ExchangeOrder, bool) {
	c.finalMu.Lock()
	defer c.finalMu.Unlock()
	o, ok := c.final[orderID]
	if !ok || o.Symbol != symbol {
		return nil, false
	}
	return &o, true
}

// orderRows are the orders of one market that a lookup lists: the finished ones,
// from the history, and the open ones.
type orderRows struct {
	finished, open       []map[string]any
	finishedErr, openErr error
}

// lookUp asks both lists for the orders of a market that filter picks.
func (c *Client) lookUp(ctx context.Context, market string, filter map[string]any) orderRows {
	params := map[string]any{"market": market}
	for k, v := range filter {
		params[k] = v
	}
	var out orderRows
	out.open, out.openErr = c.private.list(ctx, pathOpenOrders, params)
	var reply any
	if err := c.private.post(ctx, pathOrderHistory, params, &reply); err != nil {
		out.finishedErr = err
		return out
	}
	out.finished, out.finishedErr = ofMarket(reply, market)
	return out
}

// matching are the orders among the rows for which is is true, each once, a
// finished row before an open one of the same order.
func (r orderRows) matching(symbol string, is func(map[string]any) bool) ([]*domain.ExchangeOrder, error) {
	var out []*domain.ExchangeOrder
	seen := map[string]bool{}
	for _, list := range []struct {
		rows     []map[string]any
		finished bool
	}{{r.finished, true}, {r.open, false}} {
		for _, row := range list.rows {
			if !is(row) {
				continue
			}
			order, err := orderOf(row, symbol)
			if err != nil {
				return nil, err
			}
			if seen[order.ExchangeOrderID] {
				continue
			}
			seen[order.ExchangeOrderID] = true
			if list.finished {
				order.Status = finishedStatus(order)
			} else {
				order.Status = orderOpen
				order.RequestedQty, _ = base.InfoDecimal(row, "amount")
			}
			out = append(out, order)
		}
	}
	return out, nil
}

// FetchOrder retrieves an order by its exchange-assigned ID. Where the venue does
// not list a finished order yet, the reply that sent it is its word on it.
func (c *Client) FetchOrder(ctx context.Context, orderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "whitebit fetch order " + orderID
	market, err := c.marketID(symbol)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	id, err := strconv.ParseInt(orderID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s: not an order ID of WhiteBIT", what)
	}
	rows := c.lookUp(ctx, market, map[string]any{"orderId": id})
	found, err := rows.matching(symbol, func(row map[string]any) bool {
		return base.FirstNonEmpty(base.InfoString(row, "orderId"), base.InfoString(row, "id")) == orderID
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if len(found) > 0 {
		return found[0], nil
	}
	if o, ok := c.finalReply(orderID, symbol); ok {
		return o, nil
	}
	return nil, fmt.Errorf("%s: %w", what, errors.Join(errNotListed, rows.openErr, rows.finishedErr))
}

// FetchOrderByClientID retrieves an order by the clientOrderId it was sent with.
// It never returns ErrOrderNotFound: WhiteBIT writes its order history behind the
// fill, so an order it does not list may exist all the same.
func (c *Client) FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "whitebit fetch order by client order ID " + clientOrderID
	if clientOrderID == "" {
		return nil, fmt.Errorf("%s: no client order ID", what)
	}
	market, err := c.marketID(symbol)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	rows := c.lookUp(ctx, market, map[string]any{"clientOrderId": clientOrderID})
	found, err := rows.matching(symbol, func(row map[string]any) bool {
		return base.InfoString(row, "clientOrderId") == clientOrderID
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return nil, fmt.Errorf("%s: %w", what, errors.Join(errNotListed, rows.openErr, rows.finishedErr))
	}
	return nil, fmt.Errorf("%s: the venue lists %d orders with it: settle them by hand", what, len(found))
}

// SetMarginMode sets the account's leverage. WhiteBIT has cross margin alone, so
// any other mode is refused. Its leverage is one setting of the whole account,
// which it changes only while the account holds no position and no order, so it
// is left alone where it already is what is asked for.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	what := fmt.Sprintf("whitebit set margin mode %s %s", symbol, mode)
	if mode != marginModeCross {
		return fmt.Errorf("%s: WhiteBIT has cross margin alone: a position is held there only if "+
			"whitebit is named in trader.cross_margin_exchanges", what)
	}
	if leverage <= 0 {
		return nil
	}
	if !slices.Contains(leverages, leverage) {
		return fmt.Errorf("%s: leverage %d: WhiteBIT takes %v", what, leverage, leverages)
	}
	// Orders are sent without a position side, which is one-way mode. The mode is
	// the operator's and is never changed.
	hedge, err := c.private.object(ctx, pathHedgeMode, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	switch hedge["hedgeMode"] {
	case false:
	case true:
		return fmt.Errorf("%s: the account is in hedge mode, and Gembo trades in one-way mode: switch it at WhiteBIT", what)
	default:
		return fmt.Errorf("%s: %w: no position mode", what, errUnreadable)
	}
	current, err := c.accountSummary(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if current.leverage == leverage {
		return nil
	}
	reply, err := c.private.object(ctx, pathLeverage, map[string]any{"leverage": leverage})
	if err != nil {
		return fmt.Errorf("%s: leverage %d, which is one setting of the whole account and changes only "+
			"while it holds no position and no order: %w", what, leverage, err)
	}
	if set := base.InfoString(reply, "leverage"); set != strconv.Itoa(leverage) {
		return fmt.Errorf("%s: %w: the account is at leverage %q, not %d", what, errUnreadable, set, leverage)
	}
	return nil
}

// summary is what is read of the collateral account's summary.
type summary struct {
	leverage   int
	freeMargin decimal.Decimal
}

func (c *Client) accountSummary(ctx context.Context) (summary, error) {
	row, err := c.private.object(ctx, pathSummary, nil)
	if err != nil {
		return summary{}, err
	}
	leverage, err := strconv.Atoi(base.InfoString(row, "leverage"))
	if err != nil || leverage <= 0 {
		return summary{}, fmt.Errorf("whitebit %s: %w: no leverage", pathSummary, errUnreadable)
	}
	free, ok := base.InfoDecimal(row, "freeMargin")
	if !ok || base.InfoString(row, "freeMargin") == "" {
		return summary{}, fmt.Errorf("whitebit %s: %w: no free margin", pathSummary, errUnreadable)
	}
	return summary{leverage: leverage, freeMargin: free}, nil
}

// TransferIsolatedMargin is refused: WhiteBIT has no isolated margin.
func (c *Client) TransferIsolatedMargin(_ context.Context, symbol string, _ domain.PositionSide, _ float64) error {
	return fmt.Errorf("whitebit transfer isolated margin %s: %w: WhiteBIT has cross margin alone, "+
		"so no margin is added to or taken from a position", symbol, base.ErrNotSent)
}
