// Margin mode and margin against canned replies. What OKX does with them is
// checked by the private integration test (issue #73).

package okx

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	routeLeverage = "POST www.okx.com/api/v5/account/set-leverage"
	routeMargin   = "POST www.okx.com/api/v5/account/position/margin-balance"
)

// openRow is an open BTC-USDT-SWAP net position: long if pos is positive.
func openRow(mode, pos string) string {
	return strings.Replace(positionRow("net", pos), `"mgnMode":"cross"`, `"mgnMode":"`+mode+`"`, 1)
}

// OKX takes the margin mode from each order, so every order has to say the right
// one: an open the mode that was set, a close the mode of the position.
func TestOrderSaysItsMarginMode(t *testing.T) {
	for name, tc := range map[string]struct {
		set       string   // SetMarginMode before the order, "" for none
		positions []string // what the venue holds
		close     bool     // a reduce-only sell, else an opening buy
		want      string
	}{
		"open after the mode was set":              {set: "isolated", want: "isolated"},
		"open with nothing set or open":            {want: "cross"},
		"add to a position, after a restart":       {positions: []string{openRow("isolated", "1")}, want: "isolated"},
		"close, after a restart":                   {positions: []string{openRow("isolated", "1")}, close: true, want: "isolated"},
		"close a position of the other mode":       {set: "isolated", positions: []string{openRow("cross", "1")}, close: true, want: "cross"},
		"close the mode that was set, of the two":  {set: "isolated", positions: []string{openRow("isolated", "1"), openRow("cross", "1")}, close: true, want: "isolated"},
		"a short is not what a sell closes":        {set: "isolated", positions: []string{openRow("cross", "-1")}, close: true, want: "isolated"},
		"close with nothing open, mode never set":  {close: true, want: "cross"},
		"close with nothing open, mode set before": {set: "isolated", close: true, want: "isolated"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routePositions, 200, positionList(tc.positions...))
			v.Reply(routeLeverage, 200, `{"code":"0","msg":"","data":[]}`)
			v.Reply(routePlace, 200, placed(orderID))
			ctx := context.Background()
			if tc.set != "" {
				if err := c.SetMarginMode(ctx, btc, tc.set, 2); err != nil {
					t.Fatal(err)
				}
			}

			var err error
			if tc.close {
				_, err = c.CloseMarketOrder(ctx, btc, domain.OrderSideSell, 1, orderID)
			} else {
				_, err = c.CreateMarketOrder(ctx, btc, domain.OrderSideBuy, 1, orderID)
			}
			if err != nil {
				t.Fatal(err)
			}
			var sent []map[string]any
			v.Only(routePlace).JSON(t, &sent)
			if len(sent) != 1 || sent[0]["tdMode"] != tc.want {
				t.Errorf("sent %v, want tdMode %s", sent, tc.want)
			}
		})
	}
}

// A close whose margin mode cannot be read is not sent, and is not taken for a
// closed position.
func TestCloseIsNotSentWhenThePositionCannotBeRead(t *testing.T) {
	c, v := privateClient(t)
	v.Lose(routePositions)

	_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 1, orderID)
	if err == nil || errors.Is(err, base.ErrPositionAlreadyClosed) || errors.Is(err, base.ErrOrderRejected) {
		t.Fatalf("got %v, want an error that says nothing about the order", err)
	}
	if n := len(v.Sent(routePlace)); n != 0 {
		t.Errorf("%d orders sent", n)
	}
}

func TestSetMarginModeSendsModeAndLeverage(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeLeverage, 200, `{"code":"0","msg":"","data":[]}`)

	if err := c.SetMarginMode(context.Background(), btc, "isolated", 2); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	v.Only(routeLeverage).JSON(t, &body)
	if body["instId"] != "BTC-USDT-SWAP" || body["mgnMode"] != "isolated" || body["lever"] != float64(2) && body["lever"] != "2" {
		t.Errorf("sent %v", body)
	}
}

func TestTransferIsolatedMargin(t *testing.T) {
	for name, tc := range map[string]struct {
		amount float64
		kind   string
	}{
		"add":    {0.5, "add"},
		"remove": {-0.5, "reduce"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeMargin, 200, `{"code":"0","msg":"","data":[{"amt":"0.5","instId":"BTC-USDT-SWAP","posSide":"net","type":"`+tc.kind+`"}]}`)

			if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, tc.amount); err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			v.Only(routeMargin).JSON(t, &body)
			if body["instId"] != "BTC-USDT-SWAP" || body["type"] != tc.kind || body["posSide"] != "net" ||
				body["amt"] != 0.5 && body["amt"] != "0.5" {
				t.Errorf("sent %v, want to %s 0.5", body, tc.kind)
			}
		})
	}
}

func TestTransferIsolatedMarginReportsARefusal(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeMargin, 200, `{"code":"59300","msg":"Margin call failed. Position does not exist.","data":[]}`)

	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 0.5); err == nil {
		t.Fatal("a refused transfer was taken as done")
	}
}
