// Orders against canned replies: the client order ID that goes out with each
// order, what the adapter makes of a refusal, a duplicate and a lost reply, and
// the lookup of an order by that ID (issue #67). The replies are written from
// Binance's documentation, not recorded from an account.

package binance

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	routePlace = "POST fapi.binance.com/fapi/v1/order"
	routeRead  = "GET fapi.binance.com/fapi/v1/order"
)

var orderID = clientorder.ID("position-1", "a", "open", 1)

// order is Binance's reply to an order it took or one that is read, for a
// market order that filled.
func order(clientOrderID string) string {
	return `{"orderId":8389765,"symbol":"BTCUSDT","status":"FILLED","clientOrderId":"` + clientOrderID +
		`","price":"0.00","avgPrice":"95000.00","origQty":"0.010","executedQty":"0.010","cumQty":"0.010",` +
		`"cumQuote":"950.00000","timeInForce":"GTC","type":"MARKET","reduceOnly":false,"closePosition":false,` +
		`"side":"SELL","positionSide":"BOTH","stopPrice":"0.00","workingType":"CONTRACT_PRICE","priceProtect":false,` +
		`"origType":"MARKET","time":1700000000000,"updateTime":1700000000100}`
}

// params are what a request carried, in its query or its form body.
func params(t *testing.T, r privatetest.Request) url.Values {
	t.Helper()
	out := r.Form(t)
	for k, vs := range r.Query {
		out[k] = vs
	}
	return out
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
			v.Reply(routePlace, 200, order(orderID))

			got, err := tc.send(c)
			if err != nil || got == nil {
				t.Fatalf("got %v, %v", got, err)
			}
			if got.ClientOrderID != orderID || got.ExchangeOrderID != "8389765" {
				t.Errorf("order %+v: want the venue's ID and ours", got)
			}
			p := params(t, v.Only(routePlace))
			if p.Get("newClientOrderId") != orderID {
				t.Errorf("sent newClientOrderId %q, want %q", p.Get("newClientOrderId"), orderID)
			}
			if sent := p.Get("reduceOnly") == "true"; sent != tc.reduceOnly {
				t.Errorf("reduceOnly sent as %q, want %v", p.Get("reduceOnly"), tc.reduceOnly)
			}
		})
	}
}

// An ID the venue would not take is refused before anything is sent.
func TestOrderWithAnIDBinanceWouldNotTakeIsNotSent(t *testing.T) {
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
// anything; a lost reply, a gateway error and a venue that does not know itself
// leave the order unknown, to be looked up. A close that had nothing to
// reduce is told apart from all of these.
func TestOrderErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply         func(v *privatetest.Venue)
		rejected, dup bool
		closed        bool // a close reads it as ErrPositionAlreadyClosed
	}{
		"order rejected": {reply: func(v *privatetest.Venue) { v.Reply(routePlace, 400, `{"code":-2010,"msg":"NEW_ORDER_REJECTED"}`) }, rejected: true},
		"bad quantity": {reply: func(v *privatetest.Venue) {
			v.Reply(routePlace, 400, `{"code":-4003,"msg":"Quantity less than zero."}`)
		}, rejected: true},
		"duplicate ID": {reply: func(v *privatetest.Venue) {
			v.Reply(routePlace, 400, `{"code":-4116,"msg":"ClientOrderId is duplicated."}`)
		}, dup: true},
		// CCXT 4.5.92 did not use its own table of the futures codes and typed
		// these two as a plain ExchangeError, the type of a reply it could not
		// read. 4.5.99 types them as the refusals they are.
		"insufficient margin": {reply: func(v *privatetest.Venue) {
			v.Reply(routePlace, 400, `{"code":-2019,"msg":"Margin is insufficient."}`)
		}, rejected: true},
		"reduce-only refused": {reply: func(v *privatetest.Venue) {
			v.Reply(routePlace, 400, `{"code":-2022,"msg":"ReduceOnly Order is rejected."}`)
		}, rejected: true, closed: true},
		"lost reply":    {reply: func(v *privatetest.Venue) { v.Lose(routePlace) }},
		"gateway error": {reply: func(v *privatetest.Venue) { v.Reply(routePlace, 502, `<html>Bad Gateway</html>`) }},
		"status unknown": {reply: func(v *privatetest.Venue) {
			v.Reply(routePlace, 503, `{"code":-1007,"msg":"Timeout waiting for response from backend server. Send status unknown; execution status unknown."}`)
		}},
		"unexpected response": {reply: func(v *privatetest.Venue) {
			v.Reply(routePlace, 503, `{"code":-1006,"msg":"An unexpected response was received from the message bus. Execution status unknown."}`)
		}},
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
				wantClosed := tc.closed && action == "close"
				wantRejected := tc.rejected && !wantClosed
				if got := errors.Is(err, base.ErrOrderRejected); got != wantRejected {
					t.Errorf("ErrOrderRejected is %v, want %v: %v", got, wantRejected, err)
				}
				if got := errors.Is(err, base.ErrPositionAlreadyClosed); got != wantClosed {
					t.Errorf("ErrPositionAlreadyClosed is %v, want %v: %v", got, wantClosed, err)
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

// CCXT takes a 200 reply that is not JSON for an order with nothing in it. It
// must not look like a placed order: the caller reads a missing order ID as an
// order of unknown result.
func TestReplyThatIsNotJSONCarriesNoOrderID(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePlace, 200, `not json`)

	got, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, orderID)
	if err == nil && (got == nil || got.ExchangeOrderID != "") {
		t.Fatalf("got %+v, nil: want an error or an order with no venue ID", got)
	}
}

func TestFetchOrderByClientID(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeRead, 200, order(orderID))

	got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if err != nil || got == nil {
		t.Fatalf("got %v, %v", got, err)
	}
	if got.ClientOrderID != orderID || got.ExchangeOrderID != "8389765" || got.Status != "closed" {
		t.Errorf("got %+v", got)
	}
	q := params(t, v.Only(routeRead))
	if q.Get("origClientOrderId") != orderID || q.Get("symbol") != "BTCUSDT" || q.Get("orderId") != "" {
		t.Errorf("asked with %v: want the client order ID and no order ID", q)
	}
}

func TestFetchOrderByClientIDWhereTheVenueHasNone(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeRead, 400, `{"code":-2013,"msg":"Order does not exist."}`)

	got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if got != nil || !errors.Is(err, base.ErrOrderNotFound) {
		t.Fatalf("got %v, %v; want ErrOrderNotFound", got, err)
	}
}

// A lookup that fails says nothing about the order: it is not "not found".
func TestFetchOrderByClientIDThatFails(t *testing.T) {
	for name, reply := range map[string]func(v *privatetest.Venue){
		"lost reply":    func(v *privatetest.Venue) { v.Lose(routeRead) },
		"gateway error": func(v *privatetest.Venue) { v.Reply(routeRead, 502, `<html>Bad Gateway</html>`) },
		"refused key": func(v *privatetest.Venue) {
			v.Reply(routeRead, 401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			reply(v)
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
	v.Reply(routeRead, 200, order(orderID))

	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, orderID); err == nil {
		t.Fatal("the lost reply was not an error")
	}
	got, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if err != nil || got == nil || got.ExchangeOrderID != "8389765" {
		t.Fatalf("got %v, %v", got, err)
	}
}
