// Margin mode, leverage and margin against canned replies. What Bybit does with
// them is checked by the private integration test (issue #73).

package bybit

import (
	"context"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	routeMarginMode = "POST api.bybit.com/v5/account/set-margin-mode"
	routeLeverage   = "POST api.bybit.com/v5/position/set-leverage"
	routeAddMargin  = "POST api.bybit.com/v5/position/add-margin"
)

const done = `{"retCode":0,"retMsg":"OK","result":{},"retExtInfo":{},"time":1700000000000}`

func TestSetMarginModeSetsTheLeverageToo(t *testing.T) {
	for name, tc := range map[string]struct {
		leverageReply string
		wantErr       bool
	}{
		"leverage changed":     {done, false},
		"leverage already set": {refusal(110043, "leverage not modified"), false},
		"leverage refused":     {refusal(110013, "cannot set leverage"), true},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeMarginMode, 200, done)
			v.Reply(routeLeverage, 200, tc.leverageReply)

			err := c.SetMarginMode(context.Background(), btc, "isolated", 2)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want one: %v", err, tc.wantErr)
			}
			var mode map[string]any
			v.Only(routeMarginMode).JSON(t, &mode)
			if mode["setMarginMode"] != "ISOLATED_MARGIN" {
				t.Errorf("margin mode request = %v", mode)
			}
			var leverage map[string]any
			v.Only(routeLeverage).JSON(t, &leverage)
			for key, want := range map[string]string{
				"category": "linear", "symbol": "BTCUSDT", "buyLeverage": "2", "sellLeverage": "2",
			} {
				if leverage[key] != want {
					t.Errorf("leverage request %s = %v, want %s", key, leverage[key], want)
				}
			}
		})
	}
}

func TestTransferIsolatedMargin(t *testing.T) {
	for name, tc := range map[string]struct {
		amount float64
		sent   string
	}{
		"add":    {0.5, "0.5"},
		"remove": {-0.5, "-0.5"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeAddMargin, 200, done)

			if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, tc.amount); err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			v.Only(routeAddMargin).JSON(t, &body)
			if body["category"] != "linear" || body["symbol"] != "BTCUSDT" || body["margin"] != tc.sent || body["positionIdx"] != float64(0) {
				t.Errorf("sent %v, want margin %s on BTCUSDT", body, tc.sent)
			}
		})
	}
}

func TestTransferIsolatedMarginReportsARefusal(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeAddMargin, 200, refusal(110012, "insufficient available balance"))

	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 0.5); err == nil {
		t.Fatal("a refused transfer was taken as done")
	}
}
