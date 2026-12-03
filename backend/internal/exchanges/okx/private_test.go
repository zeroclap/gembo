// Private paths against canned replies (issue #41): the requests the adapter
// sends and what it makes of the answers, with no credentials and no network.
// See internal/exchanges/base/privatetest. A test named TestDefect... pins
// behaviour that is wrong, so that a fix has to change it.

package okx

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
	btc = "BTC/USDT:USDT"

	routeCreate    = "POST www.okx.com/api/v5/trade/batch-orders"
	routeOrder     = "GET www.okx.com/api/v5/trade/order"
	routePositions = "GET www.okx.com/api/v5/account/positions"
	routeBalance   = "GET www.okx.com/api/v5/account/balance"
	routeLeverage  = "POST www.okx.com/api/v5/account/set-leverage"
	routeBills     = "GET www.okx.com/api/v5/account/bills-archive"

	orderID = "1700000000000000001"
)

func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET www.okx.com/api/v5/public/instruments", 200, privatetest.Encode(t, map[string]any{
		"code": "0", "msg": "", "data": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	v.Reply("GET www.okx.com/api/v5/asset/currencies", 200, `{"code":"0","msg":"","data":[]}`)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAPIKey("key"), WithSecret("secret"), WithPassphrase("passphrase"))
	v.Install(c.api)
	return c, v
}

// rejection is OKX's reply to an order it refuses.
func rejection(code, message, inTime string) string {
	return `{"code":"1","msg":"All operations failed","data":[{"clOrdId":"x","ordId":"","tag":"","ts":"1","sCode":"` +
		code + `","sMsg":"` + message + `"}],"inTime":"` + inTime + `","outTime":"1700000000000200"}`
}

// sentOrder returns the one order in the one request sent to place orders.
func sentOrder(t *testing.T, v *privatetest.Venue) map[string]any {
	t.Helper()
	var orders []map[string]any
	v.Only(routeCreate).JSON(t, &orders)
	if len(orders) != 1 {
		t.Fatalf("sent %d orders", len(orders))
	}
	return orders[0]
}

func TestPrivateOrderRequests(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeCreate, "order_place.json")
	ctx := context.Background()

	check := func(name string, order map[string]any, side string, reduceOnly any) {
		t.Helper()
		for k, want := range map[string]any{
			"instId": "BTC-USDT-SWAP", "ordType": "market", "sz": "0.01", "side": side,
			"tdMode": "cross", "reduceOnly": reduceOnly,
		} {
			if order[k] != want {
				t.Errorf("%s: %s sent as %v, want %v", name, k, order[k], want)
			}
		}
		if id, _ := order["clOrdId"].(string); id == "" {
			t.Errorf("%s: no client order id", name)
		}
	}

	order, err := c.CreateMarketOrder(ctx, btc, domain.OrderSideBuy, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	check("open", sentOrder(t, v), "buy", nil)
	if order.ExchangeOrderID != orderID || order.Symbol != btc {
		t.Errorf("open: got id %q symbol %q", order.ExchangeOrderID, order.Symbol)
	}

	v.Forget()
	if _, err := c.CloseMarketOrder(ctx, btc, domain.OrderSideSell, 0.01); err != nil {
		t.Fatal(err)
	}
	check("close", sentOrder(t, v), "sell", true)
}

// OKX's reply to a new order carries the id and nothing else. The reactor's
// auto-close and rebalance record it as it is, with no fill, price or fee.
func TestDefectCreateOrderReplyHasNoFill(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeCreate, "order_place.json")

	order, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if order.Status != "" || !order.FilledQty.IsZero() || !order.AveragePrice.IsZero() || !order.FeeCost.IsZero() {
		t.Errorf("status %q filled %s average %s fee %s: want all empty",
			order.Status, order.FilledQty, order.AveragePrice, order.FeeCost)
	}
}

// The margin mode of an OKX order is set on the order itself. Every order says
// cross, also after SetMarginMode(isolated).
func TestDefectOrdersAreCrossMargin(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeLeverage, "set_leverage.json")
	v.File(routeCreate, "order_place.json")
	ctx := context.Background()

	if err := c.SetMarginMode(ctx, btc, "isolated", 2); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	v.Only(routeLeverage).JSON(t, &body)
	if body["instId"] != "BTC-USDT-SWAP" || body["mgnMode"] != "isolated" || body["lever"] != float64(2) {
		t.Errorf("set-leverage sent %v", body)
	}
	if _, err := c.CreateMarketOrder(ctx, btc, domain.OrderSideBuy, 0.01); err != nil {
		t.Fatal(err)
	}
	if mode := sentOrder(t, v)["tdMode"]; mode != "cross" {
		t.Errorf("tdMode %v; the defect has changed, update this test", mode)
	}
}

func TestPrivateFetchOrder(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeOrder, "order_details.json")

	order, err := c.FetchOrder(context.Background(), orderID, btc)
	if err != nil {
		t.Fatal(err)
	}
	if q := v.Only(routeOrder).Query; q.Get("instId") != "BTC-USDT-SWAP" || q.Get("ordId") != orderID {
		t.Errorf("sent %v", q)
	}
	for field, got := range map[string][2]string{
		"id":      {order.ExchangeOrderID, orderID},
		"symbol":  {order.Symbol, btc},
		"side":    {string(order.Side), string(domain.OrderSideBuy)},
		"status":  {order.Status, "closed"},
		"filled":  {order.FilledQty.String(), "0.01"},
		"average": {order.AveragePrice.String(), "95000.5"},
		// 0.01 contracts of 0.01 BTC each.
		"cost": {order.Cost.String(), "9.50005"},
		"fee":  {order.FeeCost.String(), "0.00475"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// pollOrder in position-manager takes "closed" for filled and gives up on
// "canceled".
func TestPrivateOrderStatuses(t *testing.T) {
	c, v := privateClient(t)
	for venue, want := range map[string]string{
		"live": "open", "partially_filled": "open", "filled": "closed",
		"canceled": "canceled", "mmp_canceled": "canceled",
	} {
		v.Reply(routeOrder, 200, `{"code":"0","msg":"","data":[{"instId":"BTC-USDT-SWAP","instType":"SWAP","ordId":"1",`+
			`"ordType":"market","side":"buy","sz":"0.01","accFillSz":"0.004","state":"`+venue+`"}]}`)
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
	v.File(routePositions, "positions.json")
	ctx := context.Background()

	pos, err := c.FetchPosition(ctx, btc)
	if err != nil || pos == nil {
		t.Fatalf("got %v, %v", pos, err)
	}
	if q := v.Only(routePositions).Query; q.Get("instId") != "BTC-USDT-SWAP" {
		t.Errorf("sent %v", q)
	}
	for field, got := range map[string][2]string{
		"symbol":             {pos.Symbol, btc},
		"side":               {string(pos.Side), string(domain.PositionSideShort)},
		"contracts":          {pos.Contracts.String(), "0.01"},
		"entry price":        {pos.EntryPrice.String(), "95000"},
		"mark price":         {pos.MarkPrice.String(), "95100"},
		"liquidation price":  {pos.LiquidationPrice.String(), "141000"},
		"unrealized pnl":     {pos.UnrealizedPnL.String(), "-0.01"},
		"leverage":           {pos.Leverage.String(), "2"},
		"margin mode":        {pos.MarginMode, "isolated"},
		"notional":           {pos.Notional.String(), "9.51"},
		"initial margin":     {pos.InitialMargin.String(), "4.75"},
		"maintenance margin": {pos.MaintenanceMargin.String(), "0.04"},
		"margin ratio":       {pos.MarginRatio.String(), "0.0084"},
		"collateral":         {pos.Collateral.String(), "4.74"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}

	v.Reply(routePositions, 200, strings.Replace(privatetest.Read(t, "positions.json"), `"pos": "-0.01"`, `"pos": "0"`, 1))
	if pos, err := c.FetchPosition(ctx, btc); err != nil || pos != nil {
		t.Errorf("flat row: got %v, %v; want no position", pos, err)
	}
}

// With nothing open OKX can answer an empty list, which is an error here and
// not "no position": reconciliation then skips the leg, so a leg closed on the
// venue goes unnoticed. CCXT 4.5.44 panicked instead.
func TestDefectNoPositionIsAnError(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePositions, 200, `{"code":"0","msg":"","data":[]}`)

	pos, err := c.FetchPosition(context.Background(), btc)
	if err == nil || pos != nil || !strings.Contains(err.Error(), "could not find a position") {
		t.Fatalf("got %v, %v; if both are nil the defect is fixed, update this test", pos, err)
	}
}

func TestPrivateFetchBalance(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeBalance, "balance.json")

	balances, err := c.FetchBalance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(balances) != 1 || balances[0].Currency != "USDT" || balances[0].Free.String() != "150" ||
		balances[0].Used.String() != "50" || balances[0].Total.String() != "200" {
		t.Errorf("got %+v", balances)
	}
}

func TestDefectTransferIsolatedMarginUnsupported(t *testing.T) {
	c, v := privateClient(t)

	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 1); err == nil {
		t.Fatal("expected CCXT's setMargin to be unsupported")
	}
	if sent := v.Sent("POST www.okx.com/api/v5/account/position/margin-balance"); len(sent) != 0 {
		t.Errorf("margin-balance sent %v", sent)
	}
}

// The limit sent is twice the 100 that OKX documents as the most.
func TestPrivateFundingHistory(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeBills, "bills.json")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.FundingHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows := privatetest.Receive(t, ch)
	q := v.Sent(routeBills)[0].Query
	if q.Get("instType") != "SWAP" || q.Get("type") != "8" || q.Get("begin") == "" {
		t.Errorf("sent %v", q)
	}
	if len(rows) != 1 || rows[0].ID != "700000000000000001" || rows[0].Symbol != btc ||
		rows[0].Amount.String() != "-0.095" || rows[0].Currency != "USDT" {
		t.Errorf("got %+v", rows)
	}
}

// The documented maximum for a page of bills is 100, and 200 is asked for.
func TestDefectFundingHistoryLimit(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeBills, "bills.json")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.FundingHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	privatetest.Receive(t, ch)
	if limit := v.Sent(routeBills)[0].Query.Get("limit"); limit != "200" {
		t.Errorf("sent limit %q: the defect has changed, update this test", limit)
	}
}

// 51169 is OKX's answer to a reduce-only order with nothing to reduce.
func TestPrivateCloseRejections(t *testing.T) {
	c, v := privateClient(t)
	for _, tc := range []struct {
		code   string
		closed bool
	}{
		{"51169", true},
		{"51008", false},
		{"51020", false},
		{"51205", false},
	} {
		v.Reply(routeCreate, 200, rejection(tc.code, "refused", "1700000000000100"))
		_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
		if err == nil || errors.Is(err, base.ErrPositionAlreadyClosed) != tc.closed {
			t.Errorf("%s: already closed %v, want %v (%v)", tc.code, !tc.closed, tc.closed, err)
		}
	}
}

// The code is looked for anywhere in the reply, so the digits in a timestamp
// are enough for an order refused for another reason to count as already closed.
func TestDefectClosedCodeMatchesAnywhere(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeCreate, 200, rejection("51149", "Order timed out", "1700051169000100"))

	_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Fatalf("got %v; the defect is fixed, update this test", err)
	}
}

// When the outcome of an order is unknown the caller gets an error and no order
// id: CCXT makes up a client order id, but it is not returned (issue #67).
// Nothing is sent twice.
func TestPrivateOrderOutcomeUnknown(t *testing.T) {
	c, v := privateClient(t)
	for name, set := range map[string]func(){
		"request timeout": func() {
			v.Reply(routeCreate, 200, `{"code":"50004","msg":"API endpoint request timeout","data":[]}`)
		},
		"system error":    func() { v.Reply(routeCreate, 200, `{"code":"50026","msg":"System error","data":[]}`) },
		"gateway error":   func() { v.Reply(routeCreate, 502, "<html>Bad Gateway</html>") },
		"truncated reply": func() { v.Reply(routeCreate, 200, `{"code":"0","data":[{"ordId":"17`) },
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
