package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

var (
	_ base.PrivateExchange        = (*Client)(nil)
	_ base.PositionStreamReporter = (*Client)(nil)
)

const (
	// slippagePct is how far past the best price, in percent, the limit of a
	// market order is set. The venue has no market order: one is a limit order
	// that takes what it can at once and is then cancelled (IOC), and it needs a
	// price. 5 is what the venue's own SDK uses.
	slippagePct = 5
	// priceDigits is how many significant figures the venue takes in a price, and
	// priceDecimals, less the contract's size decimals, how many decimals. A whole
	// number is always taken.
	priceDigits   = 5
	priceDecimals = 6

	// usdcUnits is what 1 USDC is in the units a margin change is stated in.
	usdcUnits = 1_000_000
)

// How the venue says no. It gives no codes, only text, so these are matched.
var (
	// nothingToReduce is a reduce-only order on a contract with no position to
	// reduce: "Reduce only order would increase position."
	nothingToReduce = regexp.MustCompile(`(?i)reduce.only order would increase position`)
	// duplicateOrder is a guess: the venue documents no text for a client order ID
	// that is in use.
	duplicateOrder = regexp.MustCompile(`(?i)(cloid|client order id).*(duplicate|exists|used)|duplicate.*(cloid|client order id)`)
	// saysNothing is a refusal of the message and not of the order: one with this
	// nonce was taken before, and could have been this order.
	saysNothing = regexp.MustCompile(`(?i)nonce`)
)

// HasCredentials returns true if a usable credential is configured.
func (c *Client) HasCredentials() bool { return c.agent != "" }

// The venue's client order ID ("cloid") is 128 bits, written as 0x and 32 hex
// digits. Gembo's is "g" and 31 hex digits, so the letter is replaced by a digit,
// always the same, and back.
const (
	ownPrefix   = "g"
	cloidPrefix = "0xe"
)

func cloidOf(clientOrderID string) string {
	return cloidPrefix + strings.TrimPrefix(clientOrderID, ownPrefix)
}

// clientIDOf is Gembo's client order ID of a cloid, or the cloid itself if it is
// not one of Gembo's.
func clientIDOf(cloid string) string {
	if digits, ok := strings.CutPrefix(cloid, cloidPrefix); ok && clientorder.Check(exchangeID, ownPrefix+digits) == nil {
		return ownPrefix + digits
	}
	return cloid
}

// contract is what an action needs to know of a contract.
type contract struct {
	coin         string
	asset        int // its index in the venue's list, which an action names it by
	sizeDecimals int32
}

// contractOf reads a contract from the venue's market list, which is read again
// for one listed since (ccxtutil.ContractAPI).
func (c *Client) contractOf(symbol string) (contract, error) {
	venue, ok := ccxtutil.VenueSymbol(exchangeID, symbol)
	if !ok {
		return contract{}, fmt.Errorf("no contract is named %s", symbol)
	}
	api, err := c.depthAPI.For(venue)
	if err != nil {
		return contract{}, err
	}
	market, err := marketInfo(api, venue)
	if err != nil {
		return contract{}, err
	}
	asset, err := strconv.Atoi(base.InfoString(market, "baseId"))
	if err != nil {
		return contract{}, fmt.Errorf("%s: its market states no index", symbol)
	}
	info, _ := market["info"].(map[string]any)
	decimals, err := strconv.ParseInt(base.InfoString(info, "szDecimals"), 10, 32)
	coin, _ := market["baseName"].(string)
	if err != nil || coin == "" {
		return contract{}, fmt.Errorf("%s: its market states no size decimals or no coin", symbol)
	}
	return contract{coin: coin, asset: asset, sizeDecimals: int32(decimals)}, nil
}

// marketInfo is CCXT's market of a symbol, with its panic for one it does not
// know turned into an error.
func marketInfo(api interface {
	Market(symbol any) map[string]any
}, symbol string) (market map[string]any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("market of %s: %v", symbol, r)
		}
	}()
	if market = api.Market(symbol); market == nil {
		return nil, fmt.Errorf("market of %s: none", symbol)
	}
	return market, nil
}

// size is an amount as an order states it. One that is not a whole number of the
// contract's steps is refused and not rounded.
func (k contract) size(amount float64) (decimal.Decimal, error) {
	size := decimal.NewFromFloat(amount)
	if !size.IsPositive() || !size.Equal(size.Truncate(k.sizeDecimals)) {
		return size, fmt.Errorf("size %s is not a whole number of steps of %s", size, decimal.New(1, -k.sizeDecimals))
	}
	return size, nil
}

// limit is the price of a market order that takes from a book whose best price is
// best: slippagePct past it, rounded away from it to a price the venue takes.
func (k contract) limit(best decimal.Decimal, buy bool) decimal.Decimal {
	decimals := max(0, priceDecimals-k.sizeDecimals)
	// The place of the last of priceDigits figures of p.
	places := func(p decimal.Decimal) int32 {
		first := int32(p.NumDigits()) + p.Exponent() - 1
		return max(0, min(decimals, priceDigits-1-first))
	}
	slip := best.Mul(decimal.New(slippagePct, -2))
	if buy {
		p := best.Add(slip)
		return p.RoundCeil(places(p))
	}
	p := best.Sub(slip)
	return decimal.Max(p.RoundFloor(places(p)), decimal.New(1, -decimals))
}

// bestPrice is the best price an order would take: the lowest ask for a buy and
// the highest bid for a sell, read now.
func (c *Client) bestPrice(coin string, buy bool) (decimal.Decimal, error) {
	var book struct {
		Levels [][]struct {
			Price decimal.Decimal `json:"px"`
		} `json:"levels"` // bids, then asks
	}
	if err := c.postInfoWith("l2Book", map[string]any{"coin": coin}, &book); err != nil {
		return decimal.Zero, err
	}
	side := 0
	if buy {
		side = 1
	}
	if len(book.Levels) != 2 || len(book.Levels[side]) == 0 || !book.Levels[side][0].Price.IsPositive() {
		return decimal.Zero, errors.New("its book has no price to take")
	}
	return book.Levels[side][0].Price, nil
}

// orderOutcome is what the venue says of one order of an action.
type orderOutcome struct {
	Error  string `json:"error"`
	Filled *struct {
		OrderID int64           `json:"oid"`
		Size    decimal.Decimal `json:"totalSz"`
		Average decimal.Decimal `json:"avgPx"`
	} `json:"filled"`
	Resting *struct {
		OrderID int64 `json:"oid"`
	} `json:"resting"`
}

// CreateMarketOrder places an order that takes at once what the book holds up to
// slippagePct past its best price (see slippagePct). A call that fails with
// neither ErrOrderRejected nor ErrDuplicateClientOrderID may still have placed
// the order: see FetchOrderByClientID.
func (c *Client) CreateMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	order, err := c.placeOrder(symbol, side, amount, clientOrderID, false)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid create market order %s %s: %w", side, symbol, err)
	}
	return order, nil
}

// CloseMarketOrder is CreateMarketOrder for a reduce-only order.
// Returns ErrPositionAlreadyClosed when the position is already at zero.
func (c *Client) CloseMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	order, err := c.placeOrder(symbol, side, amount, clientOrderID, true)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid close market order %s %s: %w", side, symbol, err)
	}
	return order, nil
}

func (c *Client) placeOrder(symbol string, side domain.OrderSide, amount float64, clientOrderID string, reduceOnly bool) (*domain.ExchangeOrder, error) {
	// Nothing is sent before the action, so a failure up to it is a refusal.
	refused := func(err error) error { return fmt.Errorf("%w: %w", base.ErrOrderRejected, err) }
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, refused(err)
	}
	if !c.HasCredentials() {
		return nil, refused(errNoCredential)
	}
	if side != domain.OrderSideBuy && side != domain.OrderSideSell {
		return nil, refused(fmt.Errorf("side %q", side))
	}
	k, err := c.contractOf(symbol)
	if err != nil {
		return nil, refused(err)
	}
	size, err := k.size(amount)
	if err != nil {
		return nil, refused(err)
	}
	buy := side == domain.OrderSideBuy
	best, err := c.bestPrice(k.coin, buy)
	if err != nil {
		return nil, refused(err)
	}

	var reply struct {
		Response struct {
			Data struct {
				Statuses []json.RawMessage `json:"statuses"`
			} `json:"data"`
		} `json:"response"`
	}
	sent := orderSent{
		Asset: k.asset, Buy: buy, Price: k.limit(best, buy).String(), Size: size.String(),
		ReduceOnly: reduceOnly, ClientID: cloidOf(clientOrderID),
	}
	sent.Kind.Limit.TimeInForce = "Ioc"
	if err := c.act(orderAction{Type: "order", Orders: []orderSent{sent}, Grouping: "na"}, &reply); err != nil {
		return nil, orderError(err)
	}
	statuses := reply.Response.Data.Statuses
	var outcome orderOutcome
	if len(statuses) != 1 || json.Unmarshal(statuses[0], &outcome) != nil {
		return nil, fmt.Errorf("%w: it does not say what became of the order", errUnreadable)
	}

	order := &domain.ExchangeOrder{
		ExchangeID: exchangeID, ClientOrderID: clientOrderID, Symbol: symbol, Side: side,
		RequestedQty: size, Status: "open", RawResponse: statuses[0],
	}
	switch {
	case outcome.Filled != nil && outcome.Filled.OrderID > 0:
		order.ExchangeOrderID = strconv.FormatInt(outcome.Filled.OrderID, 10)
		order.FilledQty, order.AveragePrice = outcome.Filled.Size, outcome.Filled.Average
		order.Cost = order.FilledQty.Mul(order.AveragePrice)
		order.Status = "closed"
	case outcome.Resting != nil && outcome.Resting.OrderID > 0:
		order.ExchangeOrderID = strconv.FormatInt(outcome.Resting.OrderID, 10)
	default:
		return nil, fmt.Errorf("%w: it does not say what became of the order", errUnreadable)
	}
	return order, nil
}

// orderError says what a failed order call tells about the order (issue #67).
func orderError(err error) error {
	text := refusal(err)
	switch {
	case text == "" || saysNothing.MatchString(text):
		return err
	case duplicateOrder.MatchString(text):
		return fmt.Errorf("%w: %w", base.ErrDuplicateClientOrderID, err)
	case nothingToReduce.MatchString(text):
		return fmt.Errorf("%w: %w", base.ErrPositionAlreadyClosed, err)
	}
	return fmt.Errorf("%w: %w", base.ErrOrderRejected, err)
}

// FetchOrder retrieves an order by its exchange-assigned ID.
func (c *Client) FetchOrder(_ context.Context, orderID, symbol string) (*domain.ExchangeOrder, error) {
	oid, err := strconv.ParseInt(orderID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch order %q: not an order ID", orderID)
	}
	order, err := c.orderStatus(oid, symbol)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch order %s: %w", orderID, err)
	}
	return order, nil
}

// FetchOrderByClientID retrieves an order by the client order ID it was sent
// with. It returns ErrOrderNotFound when the venue says it has none.
func (c *Client) FetchOrderByClientID(_ context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "hyperliquid fetch order by client order ID " + clientOrderID
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	order, err := c.orderStatus(cloidOf(clientOrderID), symbol)
	if err != nil {
		if base.IsOrderNotFound(err) {
			return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderNotFound, err)
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return order, nil
}

// orderStatus reads an order by the venue's ID (a number) or its cloid. The venue
// states neither an average price nor a fee for one, so those of an order that
// filled come from its fills. Until every one of those is listed the order is
// said to be open, so that a caller asks again.
func (c *Client) orderStatus(id any, symbol string) (*domain.ExchangeOrder, error) {
	var reply struct {
		Status string `json:"status"`
		Order  struct {
			Order struct {
				Coin     string           `json:"coin"`
				Side     string           `json:"side"`
				Left     *decimal.Decimal `json:"sz"`
				Size     *decimal.Decimal `json:"origSz"`
				OrderID  int64            `json:"oid"`
				Time     int64            `json:"timestamp"` // ms
				ClientID string           `json:"cloid"`
			} `json:"order"`
			Status string `json:"status"`
		} `json:"order"`
	}
	var raw json.RawMessage
	if err := c.askAccount("orderStatus", map[string]any{"oid": id}, &raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("orderStatus: %w: %w", errUnreadable, err)
	}
	o := reply.Order.Order
	if reply.Status != "order" || o.OrderID <= 0 || o.Left == nil || o.Size == nil || (o.Side != "A" && o.Side != "B") {
		return nil, fmt.Errorf("orderStatus: %w: it is not an order", errUnreadable)
	}
	if got, ours := symbolOfCoin(o.Coin); !ours || got != symbol {
		return nil, fmt.Errorf("the order is of %s, not %s", o.Coin, symbol)
	}
	order := &domain.ExchangeOrder{
		ExchangeID: exchangeID, ExchangeOrderID: strconv.FormatInt(o.OrderID, 10), ClientOrderID: clientIDOf(o.ClientID),
		Symbol: symbol, Side: domain.OrderSideSell, RequestedQty: *o.Size, FilledQty: o.Size.Sub(*o.Left),
		Status: orderState(reply.Order.Status), RawResponse: raw,
	}
	if o.Side == "B" {
		order.Side = domain.OrderSideBuy
	}
	if order.Status == "open" || !order.FilledQty.IsPositive() {
		return order, nil
	}

	// A second before, in case the two clocks of the venue differ.
	fills, err := allPages(time.UnixMilli(o.Time).Add(-time.Second), fillsPageMax, c.fillsPage)
	if err != nil {
		return nil, err
	}
	var filled decimal.Decimal
	for _, f := range fills {
		if f.OrderID == o.OrderID {
			filled = filled.Add(f.Size)
			order.Cost = order.Cost.Add(f.Size.Mul(f.Price))
			order.FeeCost = order.FeeCost.Add(*f.Fee)
		}
	}
	if !filled.Equal(order.FilledQty) {
		order.Status, order.Cost, order.FeeCost = "open", decimal.Zero, decimal.Zero
		return order, nil
	}
	order.AveragePrice = order.Cost.Div(filled)
	// What an order took before the rest of it was cancelled is filled, and the
	// amount says how much.
	order.Status = "closed"
	return order, nil
}

// orderState is CCXT's word for a status of the venue's, which has some twenty
// that end an order ("iocCancelRejected", "marginCanceled"). One that is not known
// is not an end.
func orderState(status string) string {
	s := strings.ToLower(status)
	switch {
	case s == "filled":
		return "closed"
	case strings.Contains(s, "reject"):
		return "rejected"
	case strings.Contains(s, "cancel"):
		return "canceled"
	}
	return "open"
}

// SetMarginMode sets the margin mode ("cross" or "isolated") and the leverage of
// a contract, which the venue takes as one. With no leverage given, the one in
// force is kept.
func (c *Client) SetMarginMode(_ context.Context, symbol string, mode string, leverage int) error {
	what := fmt.Sprintf("hyperliquid set margin mode %s %s %d", symbol, mode, leverage)
	if mode != "cross" && mode != "isolated" {
		return fmt.Errorf("%s: no such mode", what)
	}
	k, err := c.contractOf(symbol)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if leverage <= 0 {
		var current struct {
			Leverage struct {
				Value int `json:"value"`
			} `json:"leverage"`
		}
		if err := c.askAccount("activeAssetData", map[string]any{"coin": k.coin}, &current); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if leverage = current.Leverage.Value; leverage <= 0 {
			return fmt.Errorf("%s: %w: the leverage in force is not stated", what, errUnreadable)
		}
	}
	action := leverageAction{Type: "updateLeverage", Asset: k.asset, IsCross: mode == "cross", Leverage: leverage}
	if err := c.act(action, nil); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// TransferIsolatedMargin adjusts the isolated margin for a position.
// A positive amount adds margin; a negative amount removes margin.
func (c *Client) TransferIsolatedMargin(_ context.Context, symbol string, side domain.PositionSide, amount float64) error {
	what := fmt.Sprintf("hyperliquid transfer isolated margin %s %.4f", symbol, amount)
	units := decimal.NewFromFloat(amount).Mul(decimal.NewFromInt(usdcUnits)).IntPart()
	if units == 0 {
		return fmt.Errorf("%s: %w: less than the smallest unit of USDC", what, base.ErrNotSent)
	}
	k, err := c.contractOf(symbol)
	if err != nil {
		return fmt.Errorf("%s: %w: %w", what, base.ErrNotSent, err)
	}
	action := marginAction{Type: "updateIsolatedMargin", Asset: k.asset, IsBuy: side == domain.PositionSideLong, Units: int(units)}
	if err := c.act(action, nil); err != nil {
		// A refusal of the venue is told apart from no reply, as an order's is.
		return fmt.Errorf("%s: %w", what, orderError(err))
	}
	return nil
}
