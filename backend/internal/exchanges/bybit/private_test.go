// Private paths against canned replies (issue #41): the requests the adapter
// sends and what it makes of the answers, with no credentials and no network.
// See internal/exchanges/base/privatetest. A test named TestDefect... pins
// behaviour that is wrong, so that a fix has to change it.

package bybit

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	btc = "BTC/USDT:USDT"

	routeCreate     = "POST api.bybit.com/v5/order/create"
	routeOrder      = "GET api.bybit.com/v5/order/realtime"
	routePosition   = "GET api.bybit.com/v5/position/list"
	routeBalance    = "GET api.bybit.com/v5/account/wallet-balance"
	routeMarginMode = "POST api.bybit.com/v5/account/set-margin-mode"
	routeExecutions = "GET api.bybit.com/v5/execution/list"

	orderID = "1700000000000000001"
)

func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET api.bybit.com/v5/market/instruments-info", 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK", "time": 1700000000000,
		"result": map[string]any{
			"category": "linear", "nextPageCursor": "",
			"list": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
		},
	}))
	v.File("GET api.bybit.com/v5/asset/coin/query-info", "coin_info.json")
	v.File("GET api.bybit.com/v5/user/query-api", "api_key.json")
	v.File("GET api.bybit.com/v5/account/info", "account_info.json")

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)), WithAPIKey("key"), WithSecret("secret"))
	v.Install(c.api)
	return c, v
}

// rejection is Bybit's reply to a request it refuses.
func rejection(code, message string) string {
	return `{"retCode":` + code + `,"retMsg":"` + message + `","result":{},"retExtInfo":{},"time":1700000000000}`
}

func TestPrivateOrderRequests(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeCreate, "order_create.json")
	ctx := context.Background()

	want := map[string]any{"category": "linear", "symbol": "BTCUSDT", "side": "Buy", "orderType": "Market", "qty": "0.01"}
	order, err := c.CreateMarketOrder(ctx, btc, domain.OrderSideBuy, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	v.Only(routeCreate).JSON(t, &body)
	if !maps.Equal(body, want) {
		t.Errorf("open: sent %v, want %v", body, want)
	}
	if order.ExchangeOrderID != orderID || order.Symbol != btc {
		t.Errorf("open: got id %q symbol %q", order.ExchangeOrderID, order.Symbol)
	}

	v.Forget()
	if _, err := c.CloseMarketOrder(ctx, btc, domain.OrderSideSell, 0.01); err != nil {
		t.Fatal(err)
	}
	want["side"], want["reduceOnly"] = "Sell", true
	body = nil
	v.Only(routeCreate).JSON(t, &body)
	if !maps.Equal(body, want) {
		t.Errorf("close: sent %v, want %v", body, want)
	}
}

// Bybit's reply to order/create carries the id and nothing else. The reactor's
// auto-close and rebalance record it as it is, with no fill, price or fee.
func TestDefectCreateOrderReplyHasNoFill(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeCreate, "order_create.json")

	order, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if order.Status != "" || !order.FilledQty.IsZero() || !order.AveragePrice.IsZero() || !order.FeeCost.IsZero() {
		t.Errorf("status %q filled %s average %s fee %s: want all empty",
			order.Status, order.FilledQty, order.AveragePrice, order.FeeCost)
	}
}

func TestPrivateFetchOrder(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeOrder, "order_realtime.json")

	order, err := c.FetchOrder(context.Background(), orderID, btc)
	if err != nil {
		t.Fatal(err)
	}
	q := v.Only(routeOrder).Query
	if q.Get("category") != "linear" || q.Get("symbol") != "BTCUSDT" || q.Get("orderId") != orderID || q.Has("acknowledged") {
		t.Errorf("sent %v", q)
	}
	for field, got := range map[string][2]string{
		"id":      {order.ExchangeOrderID, orderID},
		"symbol":  {order.Symbol, btc},
		"side":    {string(order.Side), string(domain.OrderSideBuy)},
		"status":  {order.Status, "closed"},
		"filled":  {order.FilledQty.String(), "0.01"},
		"average": {order.AveragePrice.String(), "95000.5"},
		"cost":    {order.Cost.String(), "950.005"},
		"fee":     {order.FeeCost.String(), "0.52250275"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// pollOrder in position-manager takes "closed" for filled and gives up on
// "canceled", "expired" and "rejected".
func TestPrivateOrderStatuses(t *testing.T) {
	c, v := privateClient(t)
	for venue, want := range map[string]string{
		"New": "open", "PartiallyFilled": "open", "Filled": "closed",
		// Part filled, rest cancelled: reported as closed, with the part in FilledQty.
		"PartiallyFilledCanceled": "closed",
		"Cancelled":               "canceled", "Deactivated": "canceled", "Rejected": "rejected",
	} {
		v.Reply(routeOrder, 200, `{"retCode":0,"retMsg":"OK","time":1,"result":{"category":"linear","list":[`+
			`{"orderId":"1","symbol":"BTCUSDT","side":"Buy","orderType":"Market","qty":"0.010","cumExecQty":"0.004","orderStatus":"`+venue+`"}]}}`)
		order, err := c.FetchOrder(context.Background(), "1", btc)
		if err != nil {
			t.Fatalf("%s: %v", venue, err)
		}
		if order.Status != want || order.FilledQty.String() != "0.004" {
			t.Errorf("%s: got status %q filled %s, want %q 0.004", venue, order.Status, order.FilledQty, want)
		}
	}
}

func TestPrivateFetchPosition(t *testing.T) {
	c, v := privateClient(t)
	v.File(routePosition, "position_list.json")
	ctx := context.Background()

	pos, err := c.FetchPosition(ctx, btc)
	if err != nil || pos == nil {
		t.Fatalf("got %v, %v", pos, err)
	}
	if q := v.Only(routePosition).Query; q.Get("category") != "linear" || q.Get("symbol") != "BTCUSDT" {
		t.Errorf("sent %v", q)
	}
	for field, got := range map[string][2]string{
		"symbol":             {pos.Symbol, btc},
		"side":               {string(pos.Side), string(domain.PositionSideShort)},
		"contracts":          {pos.Contracts.String(), "0.01"},
		"entry price":        {pos.EntryPrice.String(), "95000"},
		"mark price":         {pos.MarkPrice.String(), "95100"},
		"liquidation price":  {pos.LiquidationPrice.String(), "141000"},
		"unrealized pnl":     {pos.UnrealizedPnL.String(), "-1"},
		"leverage":           {pos.Leverage.String(), "2"},
		"notional":           {pos.Notional.String(), "950"},
		"initial margin":     {pos.InitialMargin.String(), "475.5"},
		"maintenance margin": {pos.MaintenanceMargin.String(), "4.7"},
		// Bybit deprecated tradeMode (always 0) and CCXT reports no mode.
		"margin mode": {pos.MarginMode, ""},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}

	for name, body := range map[string]string{
		"flat row":   privatetest.Read(t, "position_flat.json"),
		"empty list": `{"retCode":0,"retMsg":"OK","result":{"category":"linear","list":[]},"time":1}`,
	} {
		v.Reply(routePosition, 200, body)
		if pos, err := c.FetchPosition(ctx, btc); err != nil || pos != nil {
			t.Errorf("%s: got %v, %v; want no position", name, pos, err)
		}
	}
}

func TestPrivateFetchBalance(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeBalance, "wallet_balance.json")

	balances, err := c.FetchBalance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Only(routeBalance).Query.Get("accountType"); got != "UNIFIED" {
		t.Errorf("accountType %q", got)
	}
	if len(balances) != 1 || balances[0].Currency != "USDT" || balances[0].Free.String() != "150" ||
		balances[0].Used.String() != "50" || balances[0].Total.String() != "200" {
		t.Errorf("got %+v", balances)
	}
}

// For a unified account the margin mode is account-wide: no symbol is sent. The
// endpoint takes no leverage, and nothing calls position/set-leverage, so the
// leverage asked for is never set.
func TestDefectSetMarginModeSetsNoLeverage(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeMarginMode, "set_margin_mode.json")

	if err := c.SetMarginMode(context.Background(), btc, "isolated", 2); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	v.Only(routeMarginMode).JSON(t, &body)
	if want := map[string]any{"setMarginMode": "ISOLATED_MARGIN", "leverage": float64(2)}; !maps.Equal(body, want) {
		t.Errorf("sent %v, want %v", body, want)
	}
	if sent := v.Sent("POST api.bybit.com/v5/position/set-leverage"); len(sent) != 0 {
		t.Errorf("set-leverage sent: the defect is fixed, update this test")
	}
}

func TestDefectTransferIsolatedMarginUnsupported(t *testing.T) {
	c, v := privateClient(t)

	err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 1)
	if err == nil {
		t.Fatal("expected CCXT's setMargin to be unsupported")
	}
	if sent := v.Sent("POST api.bybit.com/v5/position/add-margin"); len(sent) != 0 {
		t.Errorf("add-margin sent %v", sent)
	}
}

// Bybit documents funding as the opposite of execFee, so this payment of 0.095
// was paid. It is recorded as received: positive is income everywhere else. The
// request also carries "size", which Bybit does not read, in place of "limit".
// The sign is to be confirmed by a recording (issue #73).
func TestDefectFundingHistorySignAndLimit(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeExecutions, "execution_funding.json")

	rows := firstFunding(t, c)
	q := v.Sent(routeExecutions)[0].Query
	if q.Get("category") != "linear" || q.Get("execType") != "Funding" || q.Get("startTime") == "" {
		t.Errorf("sent %v", q)
	}
	if q.Get("size") != "200" || q.Has("limit") {
		t.Errorf("sent size %q limit %q", q.Get("size"), q.Get("limit"))
	}
	if len(rows) != 1 || rows[0].ID != "exec-paid" || rows[0].Symbol != btc || rows[0].Currency != "USDT" {
		t.Fatalf("got %+v", rows)
	}
	if got := rows[0].Amount.String(); got != "0.095" {
		t.Errorf("amount %s, want the defect's 0.095", got)
	}
}

func firstFunding(t *testing.T, c *Client) []base.FundingHistoryEntry {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := c.FundingHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return privatetest.Receive(t, ch)
}

// A reduce-only order against no position answers 110017.
func TestPrivateCloseRejections(t *testing.T) {
	c, v := privateClient(t)
	for _, tc := range []struct {
		code, message string
		closed        bool
	}{
		{"110017", "current position is zero, cannot fix reduce-only order qty", true},
		{"110007", "Insufficient available balance", false},
		{"10001", "Qty invalid", false},
		{"10006", "Too many visits", false},
	} {
		v.Reply(routeCreate, 200, rejection(tc.code, tc.message))
		_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
		if err == nil || errors.Is(err, base.ErrPositionAlreadyClosed) != tc.closed {
			t.Errorf("%s: already closed %v, want %v (%v)", tc.code, !tc.closed, tc.closed, err)
		}
	}
}

// Every InvalidOrder counts as "already closed", whatever refused the order, so
// a close that did not happen can be recorded as done.
func TestDefectAnyInvalidOrderCountsAsClosed(t *testing.T) {
	c, v := privateClient(t)
	for code, message := range map[string]string{
		"110003": "Order price exceeds the allowable range",
		"110008": "Order has been completed or canceled",
		"110072": "OrderLinkedID is duplicate",
		"110094": "Order does not meet minimum order value 5USDT",
	} {
		v.Reply(routeCreate, 200, rejection(code, message))
		_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
		if !errors.Is(err, base.ErrPositionAlreadyClosed) {
			t.Errorf("%s: no longer counted as closed, update this test (%v)", code, err)
		}
	}
}

// When the outcome of an order is unknown the caller gets an error and no order
// id, and no client order id was sent to find it by (issue #67). Nothing is
// sent twice.
func TestPrivateOrderOutcomeUnknown(t *testing.T) {
	c, v := privateClient(t)
	for name, set := range map[string]func(){
		"server timeout":  func() { v.Reply(routeCreate, 200, rejection("10000", "Server Timeout")) },
		"gateway error":   func() { v.Reply(routeCreate, 502, "<html>Bad Gateway</html>") },
		"truncated reply": func() { v.Reply(routeCreate, 200, `{"retCode":0,"result":{"orderId":"17`) },
		"connection lost": func() { v.Lose(routeCreate) },
	} {
		set()
		v.Forget()
		order, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01)
		if err == nil || order != nil {
			t.Errorf("%s: got %v, %v; want an error and no order", name, order, err)
		}
		var body map[string]any
		v.Only(routeCreate).JSON(t, &body)
		if _, ok := body["orderLinkId"]; ok {
			t.Errorf("%s: a client order id is sent now, update this test", name)
		}
	}
}
