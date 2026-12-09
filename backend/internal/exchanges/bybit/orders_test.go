// Orders against canned replies: the client order ID that goes out with each
// order, what the adapter makes of a refusal, a duplicate and a lost reply, and
// the lookup of an order by that ID (issue #67). The replies are written from
// Bybit's documentation, not recorded from an account.

package bybit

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
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	btc = "BTC/USDT:USDT"

	routePlace   = "POST api.bybit.com/v5/order/create"
	routeOpen    = "GET api.bybit.com/v5/order/realtime"
	routeHistory = "GET api.bybit.com/v5/order/history"
)

var orderID = clientorder.ID("position-1", "a", "open", 1)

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
	v.Reply("GET api.bybit.com/v5/asset/coin/query-info", 200, `{"retCode":0,"retMsg":"OK","result":{"rows":[]},"time":1700000000000}`)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)), WithAPIKey("key"), WithSecret("secret"))
	v.Install(c.api)
	unified(v)
	return c, v
}

// placed is Bybit's reply to an order it took.
func placed(linkID string) string {
	return `{"retCode":0,"retMsg":"OK","result":{"orderId":"1321003749386327552","orderLinkId":"` + linkID +
		`"},"retExtInfo":{},"time":1700000000000}`
}

// refusal is Bybit's reply to an order it would not take.
func refusal(code int, msg string) string {
	return `{"retCode":` + itoa(code) + `,"retMsg":"` + msg + `","result":{},"retExtInfo":{},"time":1700000000000}`
}

func itoa(n int) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var out []byte
	for ; n > 0; n /= 10 {
		out = append([]byte{digits[n%10]}, out...)
	}
	return string(out)
}

// orders is Bybit's reply to a read of orders, with one that filled for each
// link ID given.
func orders(linkIDs ...string) string {
	rows := make([]string, len(linkIDs))
	for i, id := range linkIDs {
		rows[i] = `{"orderId":"1321003749386327552","orderLinkId":"` + id + `","symbol":"BTCUSDT","side":"Sell",` +
			`"orderType":"Market","orderStatus":"Filled","qty":"0.010","cumExecQty":"0.010","avgPrice":"95000",` +
			`"cumExecValue":"950","cumExecFee":"0.52","reduceOnly":false,"price":"0","timeInForce":"IOC",` +
			`"createdTime":"1700000000000","updatedTime":"1700000000100"}`
	}
	return `{"retCode":0,"retMsg":"OK","result":{"category":"linear","nextPageCursor":"","list":[` +
		strings.Join(rows, ",") + `]},"retExtInfo":{},"time":1700000000000}`
}

// unified answers what CCXT asks before it sends or reads orders, to learn the
// kind of account.
func unified(v *privatetest.Venue) {
	v.Reply("GET api.bybit.com/v5/user/query-api", 200, `{"retCode":0,"retMsg":"OK","result":{"id":"1","uta":1,"unified":1},"time":1700000000000}`)
	v.Reply("GET api.bybit.com/v5/account/info", 200, `{"retCode":0,"retMsg":"OK","result":{"unifiedMarginStatus":3,"marginMode":"REGULAR_MARGIN"},"time":1700000000000}`)
}

func TestOrderGoesOutWithItsClientOrderID(t *testing.T) {
	for name, tc := range map[string]struct {
		send       func(c *Client) (*domain.ExchangeOrder, error)
		reduceOnly bool
	}{
		"open": {func(c *Client) (*domain.ExchangeOrder, error) {
			return c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, orderID)
		}, false},
		"close": {func(c *Client) (*domain.ExchangeOrder, error) {
			return c.CloseMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, orderID)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routePlace, 200, placed(orderID))

			got, err := tc.send(c)
			if err != nil || got == nil {
				t.Fatalf("got %v, %v", got, err)
			}
			if got.ClientOrderID != orderID || got.ExchangeOrderID != "1321003749386327552" {
				t.Errorf("order %+v: want the venue's ID and ours", got)
			}
			var body map[string]any
			v.Only(routePlace).JSON(t, &body)
			if body["orderLinkId"] != orderID {
				t.Errorf("sent orderLinkId %v, want %q", body["orderLinkId"], orderID)
			}
			if sent := body["reduceOnly"] == true; sent != tc.reduceOnly {
				t.Errorf("reduceOnly sent as %v, want %v", body["reduceOnly"], tc.reduceOnly)
			}
		})
	}
}

// An ID the venue would not take is refused before anything is sent.
func TestOrderWithAnIDBybitWouldNotTakeIsNotSent(t *testing.T) {
	c, v := privateClient(t)
	for _, id := range []string{"", "has a space", "has#hash", strings.Repeat("a", 37)} {
		_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, id)
		if !errors.Is(err, base.ErrOrderRejected) {
			t.Errorf("%q: got %v, want ErrOrderRejected", id, err)
		}
		_, err = c.CloseMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, id)
		if !errors.Is(err, base.ErrOrderRejected) {
			t.Errorf("%q close: got %v, want ErrOrderRejected", id, err)
		}
	}
	if n := len(v.Sent(routePlace)); n != 0 {
		t.Errorf("%d orders sent", n)
	}
}

// What a failed call says about the order: only a refusal and a duplicate say
// anything; a lost reply and a gateway error leave the order unknown.
func TestOrderErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply         func(v *privatetest.Venue)
		rejected, dup bool
	}{
		"insufficient balance": {func(v *privatetest.Venue) { v.Reply(routePlace, 200, refusal(110007, "ab not enough for new order")) }, true, false},
		"duplicate ID":         {func(v *privatetest.Venue) { v.Reply(routePlace, 200, refusal(110072, "OrderLinkedID is duplicate")) }, false, true},
		"lost reply":           {func(v *privatetest.Venue) { v.Lose(routePlace) }, false, false},
		"gateway error":        {func(v *privatetest.Venue) { v.Reply(routePlace, 502, `<html>Bad Gateway</html>`) }, false, false},
		"no JSON":              {func(v *privatetest.Venue) { v.Reply(routePlace, 200, `not json`) }, false, false},
	} {
		for _, action := range []string{"open", "close"} {
			t.Run(name+"/"+action, func(t *testing.T) {
				c, v := privateClient(t)
				tc.reply(v)

				var err error
				if action == "open" {
					_, err = c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, orderID)
				} else {
					_, err = c.CloseMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, orderID)
				}
				if err == nil {
					t.Fatal("no error")
				}
				// A close reads an InvalidOrder as a position that is already closed
				// (isPositionAlreadyClosed), which says as much about the order: none.
				refused := errors.Is(err, base.ErrOrderRejected) ||
					action == "close" && errors.Is(err, base.ErrPositionAlreadyClosed)
				if refused != tc.rejected {
					t.Errorf("a refusal is %v, want %v: %v", refused, tc.rejected, err)
				}
				if got := errors.Is(err, base.ErrDuplicateClientOrderID); got != tc.dup {
					t.Errorf("ErrDuplicateClientOrderID is %v, want %v: %v", got, tc.dup, err)
				}
				if n := len(v.Sent(routePlace)); n != 1 {
					t.Errorf("sent %d times, want once: nothing may resend by itself", n)
				}
			})
		}
	}
}

// Bybit types an ID in use as an InvalidOrder, the same as a reduce-only order
// with nothing to reduce, which a close counts as done. An ID in use means the
// order got through, and must not be taken for that.
func TestCloseWithAnIDInUseIsNotAClosedPosition(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePlace, 200, refusal(110072, "OrderLinkedID is duplicate"))

	_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, orderID)
	if !errors.Is(err, base.ErrDuplicateClientOrderID) || errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Fatalf("got %v, want ErrDuplicateClientOrderID and not ErrPositionAlreadyClosed", err)
	}
}

// A reduce-only order against a flat position is the one refusal a close treats
// as success.
func TestCloseOfAFlatPosition(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePlace, 200, refusal(110017, "Reduce-only rule not satisfied"))

	_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, orderID)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Fatalf("got %v, want ErrPositionAlreadyClosed", err)
	}
}

// A market order has usually left the open orders by the time anyone asks, so
// the lookup goes on to the closed ones.
func TestFetchOrderByClientID(t *testing.T) {
	for name, tc := range map[string]struct {
		open, history string
		asked         []string
	}{
		"still open":   {orders(orderID), "", []string{routeOpen}},
		"already done": {orders(), orders(orderID), []string{routeOpen, routeHistory}},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeOpen, 200, tc.open)
			v.Reply(routeHistory, 200, tc.history)

			got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
			if err != nil || got == nil {
				t.Fatalf("got %v, %v", got, err)
			}
			if got.ClientOrderID != orderID || got.ExchangeOrderID != "1321003749386327552" || got.Status != "closed" {
				t.Errorf("got %+v", got)
			}
			for _, route := range tc.asked {
				q := v.Only(route).Query
				if q.Get("orderLinkId") != orderID || q.Get("symbol") != "BTCUSDT" || q.Get("orderId") != "" {
					t.Errorf("%s: asked with %v: want the client order ID and no order ID", route, q)
				}
			}
			if len(tc.asked) == 1 && len(v.Sent(routeHistory)) != 0 {
				t.Error("asked for closed orders although the order was open")
			}
		})
	}
}

func TestFetchOrderByClientIDWhereTheVenueHasNone(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeOpen, 200, orders())
	v.Reply(routeHistory, 200, orders())

	got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if got != nil || !errors.Is(err, base.ErrOrderNotFound) {
		t.Fatalf("got %v, %v; want ErrOrderNotFound", got, err)
	}
}

// A venue that answers with an order of another ID, or with two, is not a
// venue to trust with a decision about the order.
func TestFetchOrderByClientIDWithAnAnswerThatDoesNotFit(t *testing.T) {
	other := clientorder.ID("position-2", "a", "open", 1)
	for name, history := range map[string]string{
		"two orders":    orders(orderID, orderID),
		"another order": orders(other),
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeOpen, 200, orders())
			v.Reply(routeHistory, 200, history)

			got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
			if name == "another order" {
				if got != nil || !errors.Is(err, base.ErrOrderNotFound) {
					t.Fatalf("got %v, %v; want ErrOrderNotFound", got, err)
				}
				return
			}
			if got != nil || err == nil || errors.Is(err, base.ErrOrderNotFound) {
				t.Fatalf("got %v, %v; want an error that is not ErrOrderNotFound", got, err)
			}
		})
	}
}

// A lookup that fails says nothing about the order: it is not "not found".
func TestFetchOrderByClientIDThatFails(t *testing.T) {
	for name, tc := range map[string]struct {
		route string
		reply func(v *privatetest.Venue)
	}{
		"lost reply, open orders":   {routeOpen, func(v *privatetest.Venue) { v.Lose(routeOpen) }},
		"lost reply, closed orders": {routeHistory, func(v *privatetest.Venue) { v.Reply(routeOpen, 200, orders()); v.Lose(routeHistory) }},
		"gateway error":             {routeOpen, func(v *privatetest.Venue) { v.Reply(routeOpen, 502, `<html>Bad Gateway</html>`) }},
		"refused key": {routeOpen, func(v *privatetest.Venue) {
			v.Reply(routeOpen, 200, refusal(10003, "API key is invalid."))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			tc.reply(v)
			got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
			if got != nil || err == nil || errors.Is(err, base.ErrOrderNotFound) {
				t.Fatalf("got %v, %v; want an error that is not ErrOrderNotFound", got, err)
			}
		})
	}
}

// The case the whole change is for: the venue took the order and the reply was
// lost, so the order is looked up by the ID that was sent.
func TestOrderWhoseReplyWasLostIsFoundByItsClientOrderID(t *testing.T) {
	c, v := privateClient(t)
	v.Lose(routePlace)
	v.Reply(routeOpen, 200, orders())
	v.Reply(routeHistory, 200, orders(orderID))

	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, orderID); err == nil {
		t.Fatal("the lost reply was not an error")
	}
	got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if err != nil || got == nil || got.ExchangeOrderID != "1321003749386327552" {
		t.Fatalf("got %v, %v", got, err)
	}
}
