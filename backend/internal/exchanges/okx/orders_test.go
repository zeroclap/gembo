// Orders against canned replies: the client order ID that goes out with each
// order, what the adapter makes of a refusal, a duplicate and a lost reply, and
// the lookup of an order by that ID (issue #67). The replies are written from
// OKX's documentation, not recorded from an account.

package okx

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	// CCXT sends even a single order to the batch endpoint, as a list of one.
	routePlace = "POST www.okx.com/api/v5/trade/batch-orders"
	routeRead  = "GET www.okx.com/api/v5/trade/order"
)

var orderID = clientorder.ID("position-1", "a", "open", 1)

// placed is OKX's reply to an order it took.
func placed(clOrdID string) string {
	return `{"code":"0","msg":"","data":[{"clOrdId":"` + clOrdID +
		`","ordId":"312269865356374016","sCode":"0","sMsg":"","tag":"","ts":"1700000000000"}]}`
}

// refusal is OKX's reply to an order it would not take, for one sCode.
func refusal(sCode, msg string) string {
	return `{"code":"1","msg":"All operations failed","data":[{"clOrdId":"","ordId":"","sCode":"` +
		sCode + `","sMsg":"` + msg + `","tag":"","ts":"1700000000000"}]}`
}

// read is OKX's reply to a read of an order that filled.
func read(clOrdID string) string {
	return `{"code":"0","msg":"","data":[{"instType":"SWAP","instId":"BTC-USDT-SWAP","ordId":"312269865356374016",` +
		`"clOrdId":"` + clOrdID + `","side":"sell","ordType":"market","state":"filled","sz":"1","accFillSz":"1",` +
		`"avgPx":"95000","fee":"-0.0475","feeCcy":"USDT","reduceOnly":"false","cTime":"1700000000000","uTime":"1700000000100"}]}`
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

			order, err := tc.send(c)
			if err != nil || order == nil {
				t.Fatalf("got %v, %v", order, err)
			}
			if order.ClientOrderID != orderID || order.ExchangeOrderID != "312269865356374016" {
				t.Errorf("order %+v: want the venue's ID and ours", order)
			}
			var sent []map[string]any
			v.Only(routePlace).JSON(t, &sent)
			if len(sent) != 1 {
				t.Fatalf("sent %d orders in one request, want 1", len(sent))
			}
			body := sent[0]
			if body["clOrdId"] != orderID {
				t.Errorf("sent clOrdId %v, want %q", body["clOrdId"], orderID)
			}
			if got := body["reduceOnly"] == true || body["reduceOnly"] == "true"; got != tc.reduceOnly {
				t.Errorf("reduceOnly sent as %v, want %v", body["reduceOnly"], tc.reduceOnly)
			}
		})
	}
}

// An ID the venue would not take is refused before anything is sent.
func TestOrderWithAnIDOKXWouldNotTakeIsNotSent(t *testing.T) {
	c, v := privateClient(t)
	for _, id := range []string{"", "has-dash-and-is-no-good", strings.Repeat("a", 33)} {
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
// anything; a lost reply, and a reply that is not OKX's, leave the order unknown.
func TestOrderErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply         func(v *privatetest.Venue)
		rejected, dup bool
	}{
		"insufficient margin": {func(v *privatetest.Venue) {
			v.Reply(routePlace, 200, refusal("51008", "Order failed. Insufficient USDT margin"))
		}, true, false},
		"duplicate ID":  {func(v *privatetest.Venue) { v.Reply(routePlace, 200, refusal("51016", "Client order ID duplicated")) }, false, true},
		"lost reply":    {func(v *privatetest.Venue) { v.Lose(routePlace) }, false, false},
		"gateway error": {func(v *privatetest.Venue) { v.Reply(routePlace, 502, `<html>Bad Gateway</html>`) }, false, false},
		"no JSON":       {func(v *privatetest.Venue) { v.Reply(routePlace, 200, `not json`) }, false, false},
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
				if got := errors.Is(err, base.ErrOrderRejected); got != tc.rejected {
					t.Errorf("ErrOrderRejected is %v, want %v: %v", got, tc.rejected, err)
				}
				if got := errors.Is(err, base.ErrDuplicateClientOrderID); got != tc.dup {
					t.Errorf("ErrDuplicateClientOrderID is %v, want %v: %v", got, tc.dup, err)
				}
				if errors.Is(err, base.ErrPositionAlreadyClosed) {
					t.Errorf("taken for a closed position: %v", err)
				}
				if n := len(v.Sent(routePlace)); n != 1 {
					t.Errorf("sent %d times, want once: nothing may resend by itself", n)
				}
			})
		}
	}
}

// A reduce-only order against a flat position is the one refusal a close treats
// as success.
func TestCloseOfAFlatPosition(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePlace, 200, refusal("51169", "Order failed because you don't have any positions in this direction"))

	_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, orderID)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Fatalf("got %v, want ErrPositionAlreadyClosed", err)
	}
}

func TestFetchOrderByClientID(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeRead, 200, read(orderID))

	order, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if err != nil || order == nil {
		t.Fatalf("got %v, %v", order, err)
	}
	if order.ClientOrderID != orderID || order.ExchangeOrderID != "312269865356374016" || order.Status != "closed" {
		t.Errorf("got %+v", order)
	}
	q := v.Only(routeRead).Query
	if q.Get("clOrdId") != orderID || q.Get("instId") != "BTC-USDT-SWAP" || q.Get("ordId") != "" {
		t.Errorf("asked with %v: want the client order ID and no order ID", q)
	}
}

func TestFetchOrderByClientIDWhereTheVenueHasNone(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeRead, 200, `{"code":"51603","msg":"Order does not exist","data":[]}`)

	order, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if order != nil || !errors.Is(err, base.ErrOrderNotFound) {
		t.Fatalf("got %v, %v; want ErrOrderNotFound", order, err)
	}
}

// A lookup that fails says nothing about the order: it is not "not found".
func TestFetchOrderByClientIDThatFails(t *testing.T) {
	for name, reply := range map[string]func(v *privatetest.Venue){
		"lost reply":    func(v *privatetest.Venue) { v.Lose(routeRead) },
		"gateway error": func(v *privatetest.Venue) { v.Reply(routeRead, 502, `<html>Bad Gateway</html>`) },
		"refused key":   func(v *privatetest.Venue) { v.Reply(routeRead, 401, `{"code":"50111","msg":"Invalid OK-ACCESS-KEY"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			reply(v)
			order, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
			if order != nil || err == nil || errors.Is(err, base.ErrOrderNotFound) {
				t.Fatalf("got %v, %v; want an error that is not ErrOrderNotFound", order, err)
			}
		})
	}
}

// The case the whole change is for: the venue took the order and the reply was
// lost, so the order is looked up by the ID that was sent.
func TestOrderWhoseReplyWasLostIsFoundByItsClientOrderID(t *testing.T) {
	c, v := privateClient(t)
	v.Lose(routePlace)
	v.Reply(routeRead, 200, read(orderID))

	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, orderID); err == nil {
		t.Fatal("the lost reply was not an error")
	}
	order, err := c.FetchOrderByClientID(context.Background(), orderID, btc)
	if err != nil || order == nil || order.ExchangeOrderID != "312269865356374016" {
		t.Fatalf("got %v, %v", order, err)
	}
}
