// Private paths against canned replies (issue #41): the requests the adapter
// sends and what it makes of the answers, with no credentials and no network.
// See internal/exchanges/base/privatetest. A test named TestDefect... pins
// behaviour that is wrong, so that a fix has to change it.

package binance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	routeCreate       = "POST fapi.binance.com/fapi/v1/order"
	routeOrder        = "GET fapi.binance.com/fapi/v1/order"
	routeAccount      = "GET fapi.binance.com/fapi/v3/account"
	routeMarginType   = "POST fapi.binance.com/fapi/v1/marginType"
	routeIncome       = "GET fapi.binance.com/fapi/v1/income"
	routePositionRisk = "GET fapi.binance.com/fapi/v3/positionRisk"

	orderID = "1700000000001"
)

func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET fapi.binance.com/fapi/v1/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"timezone": "UTC", "serverTime": 1700000000000,
		"symbols": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	// With an API key CCXT also loads these two from the spot API.
	v.Reply("GET api.binance.com/sapi/v1/capital/config/getall", 200, `[]`)
	v.Reply("GET api.binance.com/sapi/v1/margin/allPairs", 200, `[]`)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)), WithAPIKey("key"), WithSecret("secret"))
	v.Install(c.api)
	return c, v
}

// rejection is Binance's body for a request it refuses.
func rejection(code, message string) string {
	return `{"code":` + code + `,"msg":"` + message + `"}`
}

func TestPrivateOrderRequests(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeCreate, "order_new.json")
	ctx := context.Background()

	check := func(name string, want map[string]string) {
		t.Helper()
		form := v.Only(routeCreate).Form(t)
		for k, w := range want {
			if got := form.Get(k); got != w {
				t.Errorf("%s: %s sent as %q, want %q", name, k, got, w)
			}
		}
		if _, ok := want["reduceOnly"]; !ok && form.Has("reduceOnly") {
			t.Errorf("%s: reduceOnly sent", name)
		}
		if !strings.HasPrefix(form.Get("newClientOrderId"), "x-") {
			t.Errorf("%s: client order id %q", name, form.Get("newClientOrderId"))
		}
		v.Forget()
	}

	want := map[string]string{"symbol": "BTCUSDT", "side": "BUY", "type": "MARKET", "quantity": "0.01", "newOrderRespType": "RESULT"}
	order, err := c.CreateMarketOrder(ctx, btc, domain.OrderSideBuy, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	check("open", want)
	checkFilledOrder(t, order)

	want["side"], want["reduceOnly"] = "SELL", "true"
	if _, err := c.CloseMarketOrder(ctx, btc, domain.OrderSideSell, 0.01); err != nil {
		t.Fatal(err)
	}
	check("close", want)
}

// checkFilledOrder checks the mapping of order_new.json and order_query.json.
// Binance states no fee on an order, so FeeCost stays zero (issue #69).
func checkFilledOrder(t *testing.T, order *domain.ExchangeOrder) {
	t.Helper()
	for field, got := range map[string][2]string{
		"id":      {order.ExchangeOrderID, orderID},
		"symbol":  {order.Symbol, btc},
		"side":    {string(order.Side), string(domain.OrderSideBuy)},
		"status":  {order.Status, "closed"},
		"filled":  {order.FilledQty.String(), "0.01"},
		"average": {order.AveragePrice.String(), "95000.5"},
		"cost":    {order.Cost.String(), "950.005"},
		"fee":     {order.FeeCost.String(), "0"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

func TestPrivateFetchOrder(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeOrder, "order_query.json")

	order, err := c.FetchOrder(context.Background(), orderID, btc)
	if err != nil {
		t.Fatal(err)
	}
	if q := v.Only(routeOrder).Query; q.Get("symbol") != "BTCUSDT" || q.Get("orderId") != orderID {
		t.Errorf("sent %v", q)
	}
	checkFilledOrder(t, order)
}

// pollOrder in position-manager takes "closed" for filled and gives up on
// "canceled", "expired" and "rejected", whatever part has filled.
func TestPrivateOrderStatuses(t *testing.T) {
	c, v := privateClient(t)
	for venue, want := range map[string]string{
		"NEW": "open", "PARTIALLY_FILLED": "open", "FILLED": "closed", "CANCELED": "canceled",
		"REJECTED": "rejected", "EXPIRED": "expired", "EXPIRED_IN_MATCH": "expired",
	} {
		v.Reply(routeOrder, 200, `{"orderId":1,"symbol":"BTCUSDT","side":"BUY","type":"MARKET","origQty":"0.010","executedQty":"0.004","status":"`+venue+`"}`)
		order, err := c.FetchOrder(context.Background(), "1", btc)
		if err != nil {
			t.Fatalf("%s: %v", venue, err)
		}
		if order.Status != want || order.FilledQty.String() != "0.004" {
			t.Errorf("%s: got status %q filled %s, want %q 0.004", venue, order.Status, order.FilledQty, want)
		}
	}
}

// CCXT's binance fetchPosition is for options only. It refuses before sending
// anything, so no Binance perpetual position can be read (also the case on
// CCXT 4.5.44).
func TestDefectFetchPositionUnsupported(t *testing.T) {
	c, v := privateClient(t)

	pos, err := c.FetchPosition(context.Background(), btc)
	if err == nil || pos != nil || !strings.Contains(err.Error(), "supports option markets only") {
		t.Fatalf("got %v, %v", pos, err)
	}
	if sent := v.Sent(routePositionRisk); len(sent) != 0 {
		t.Errorf("sent %v", sent)
	}
}

func TestPrivateFetchBalance(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeAccount, "account_v3.json")

	balances, err := c.FetchBalance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(balances) != 1 || balances[0].Currency != "USDT" || balances[0].Free.String() != "150" ||
		balances[0].Used.String() != "50" || balances[0].Total.String() != "200" {
		t.Errorf("got %+v", balances)
	}
}

// The margin type request has no leverage parameter. It is sent there all the
// same and nothing calls fapi/v1/leverage, so the leverage asked for is never
// set.
func TestDefectSetMarginModeSetsNoLeverage(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeMarginType, "margin_type.json")

	if err := c.SetMarginMode(context.Background(), btc, "isolated", 2); err != nil {
		t.Fatal(err)
	}
	form := v.Only(routeMarginType).Form(t)
	if form.Get("symbol") != "BTCUSDT" || form.Get("marginType") != "ISOLATED" || form.Get("leverage") != "2" {
		t.Errorf("sent %v", form)
	}
	if sent := v.Sent("POST fapi.binance.com/fapi/v1/leverage"); len(sent) != 0 {
		t.Errorf("leverage sent: the defect is fixed, update this test")
	}

	v.Forget()
	if err := c.SetMarginMode(context.Background(), btc, "cross", 0); err != nil {
		t.Fatal(err)
	}
	if form := v.Only(routeMarginType).Form(t); form.Get("marginType") != "CROSSED" || form.Has("leverage") {
		t.Errorf("cross: sent %v", form)
	}
}

// Since CCXT 4.5.92 "No need to change margin type" is an error; 4.5.44 took it
// for success. position-manager sets the mode before every open and fails the
// position on an error, so a symbol already in the configured mode cannot be
// opened.
func TestDefectMarginModeAlreadySetIsAnError(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeMarginType, 400, rejection("-4046", "No need to change margin type."))

	err := c.SetMarginMode(context.Background(), btc, "isolated", 2)
	if err == nil || !strings.Contains(err.Error(), "MarginModeAlreadySet") {
		t.Fatalf("got %v; if it is nil the defect is fixed, update this test", err)
	}
}

func TestDefectTransferIsolatedMarginUnsupported(t *testing.T) {
	c, v := privateClient(t)

	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 1); err == nil {
		t.Fatal("expected CCXT's setMargin to be unsupported")
	}
	if sent := v.Sent("POST fapi.binance.com/fapi/v1/positionMargin"); len(sent) != 0 {
		t.Errorf("positionMargin sent %v", sent)
	}
}

func TestPrivateFundingHistory(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeIncome, "income.json")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.FundingHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows := privatetest.Receive(t, ch)
	if q := v.Sent(routeIncome)[0].Query; q.Get("incomeType") != "FUNDING_FEE" || q.Get("limit") != "200" || q.Get("startTime") == "" {
		t.Errorf("sent %v", q)
	}
	if len(rows) != 1 || rows[0].ID != "9689322392" || rows[0].Symbol != btc ||
		rows[0].Amount.String() != "-0.095" || rows[0].Currency != "USDT" {
		t.Errorf("got %+v", rows)
	}
}

func TestPrivateCloseRejections(t *testing.T) {
	c, v := privateClient(t)
	for code, message := range map[string]string{
		"-2019": "Margin is insufficient.",
		"-4164": "Order's notional must be no smaller than 100.",
		"-1111": "Precision is over the maximum defined for this asset.",
	} {
		v.Reply(routeCreate, 400, rejection(code, message))
		_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
		if err == nil || errors.Is(err, base.ErrPositionAlreadyClosed) {
			t.Errorf("%s: got %v, want an error that is not already closed", code, err)
		}
	}
}

// -2022 is Binance's answer to a reduce-only order with nothing to reduce, and
// it is not recognised: CCXT Go never loads Binance's futures error codes (its
// hostname is empty, so it looks for "https://fapi./"), on 4.5.44 and 4.5.92
// alike. Order filter failures, which leave the position open, are reported as
// already closed.
func TestDefectAlreadyClosedIsInverted(t *testing.T) {
	c, v := privateClient(t)
	for _, tc := range []struct {
		code, message string
		closed        bool
	}{
		{"-2022", "ReduceOnly Order is rejected.", false},
		{"-1013", "Filter failure: LOT_SIZE", true},
		{"-1013", "Filter failure: PRICE_FILTER", true},
	} {
		v.Reply(routeCreate, 400, rejection(tc.code, tc.message))
		_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
		if err == nil || errors.Is(err, base.ErrPositionAlreadyClosed) != tc.closed {
			t.Errorf("%s %s: got %v; the defect has changed, update this test", tc.code, tc.message, err)
		}
	}
}

// When the outcome of an order is unknown the caller gets an error and no order
// id: CCXT makes up a client order id, but it is not returned (issue #67).
// Nothing is sent twice.
func TestPrivateOrderOutcomeUnknown(t *testing.T) {
	c, v := privateClient(t)
	for name, set := range map[string]func(){
		"unknown error": func() {
			v.Reply(routeCreate, 503, rejection("-1000", "Unknown error, please check your request or try again later."))
		},
		"backend timeout": func() {
			v.Reply(routeCreate, 408, rejection("-1007", "Timeout waiting for response from backend server."))
		},
		"message bus":     func() { v.Reply(routeCreate, 500, rejection("-1006", "An unexpected response was received.")) },
		"gateway error":   func() { v.Reply(routeCreate, 502, "<html>Bad Gateway</html>") },
		"connection lost": func() { v.Lose(routeCreate) },
	} {
		set()
		v.Forget()
		order, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01)
		if err == nil || order != nil {
			t.Errorf("%s: got %v, %v; want an error and no order", name, order, err)
		}
		v.Only(routeCreate)
	}
}

// A 200 whose body cannot be read is taken for success, with no order id.
func TestDefectUnreadableReplyIsSuccess(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeCreate, 200, `{"orderId":1700000000001,"symbol":"BTC`)

	order, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01)
	if err != nil || order == nil || order.ExchangeOrderID != "" {
		t.Fatalf("got %+v, %v; the defect has changed, update this test", order, err)
	}
}
