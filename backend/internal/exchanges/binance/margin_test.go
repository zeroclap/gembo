// Margin mode, leverage and margin against canned replies. What Binance does
// with them is checked by the private integration test (issue #73).

package binance

import (
	"context"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	routeMarginType     = "POST fapi.binance.com/fapi/v1/marginType"
	routeLeverage       = "POST fapi.binance.com/fapi/v1/leverage"
	routePositionMargin = "POST fapi.binance.com/fapi/v1/positionMargin"
)

func TestSetMarginModeSetsTheLeverageToo(t *testing.T) {
	const leverageSet = `{"leverage":2,"maxNotionalValue":"1000000","symbol":"BTCUSDT"}`
	for name, tc := range map[string]struct {
		status         int
		body           string
		leverageStatus int
		leverageBody   string
		wantLeverage   bool // the leverage request is sent
		wantErr        bool
	}{
		"mode changed":             {200, `{"code":200,"msg":"success"}`, 200, leverageSet, true, false},
		"mode already set":         {400, `{"code":-4046,"msg":"No need to change margin type."}`, 200, leverageSet, true, false},
		"mode cannot be changed":   {400, `{"code":-4048,"msg":"Margin type cannot be changed if there exists position."}`, 200, leverageSet, false, true},
		"leverage cannot be taken": {200, `{"code":200,"msg":"success"}`, 400, `{"code":-4028,"msg":"Leverage 2 is not valid"}`, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeMarginType, tc.status, tc.body)
			v.Reply(routeLeverage, tc.leverageStatus, tc.leverageBody)

			err := c.SetMarginMode(context.Background(), btc, "isolated", 2)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want one: %v", err, tc.wantErr)
			}
			if got := params(t, v.Only(routeMarginType)).Get("marginType"); got != "ISOLATED" {
				t.Errorf("marginType = %q, want ISOLATED", got)
			}
			if !tc.wantLeverage {
				if n := len(v.Sent(routeLeverage)); n != 0 {
					t.Errorf("leverage sent %d times after the mode was refused", n)
				}
				return
			}
			p := params(t, v.Only(routeLeverage))
			if p.Get("symbol") != "BTCUSDT" || p.Get("leverage") != "2" {
				t.Errorf("leverage request = %v, want BTCUSDT at 2", p)
			}
		})
	}
}

func TestSetMarginModeWithNoLeverageLeavesItAlone(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeMarginType, 200, `{"code":200,"msg":"success"}`)

	if err := c.SetMarginMode(context.Background(), btc, "cross", 0); err != nil {
		t.Fatal(err)
	}
	if n := len(v.Sent(routeLeverage)); n != 0 {
		t.Errorf("leverage sent %d times", n)
	}
}

// The amount is USDT, so it is sent as asked, not rounded to BTC's amount step
// of 0.001.
func TestTransferIsolatedMargin(t *testing.T) {
	for name, tc := range map[string]struct {
		amount     float64
		kind, sent string
	}{
		"add":    {0.5, "1", "0.5"},
		"finer":  {0.00012345, "1", "0.00012345"},
		"remove": {-0.5, "2", "0.5"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routePositionMargin, 200, `{"code":200,"msg":"Successfully modify position margin.","amount":0.5,"type":1}`)

			if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, tc.amount); err != nil {
				t.Fatal(err)
			}
			p := params(t, v.Only(routePositionMargin))
			if p.Get("symbol") != "BTCUSDT" || p.Get("type") != tc.kind || p.Get("amount") != tc.sent {
				t.Errorf("sent %v, want BTCUSDT type %s amount %s", p, tc.kind, tc.sent)
			}
		})
	}
}

func TestTransferIsolatedMarginReportsARefusal(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePositionMargin, 400, `{"code":-4051,"msg":"Isolated balance insufficient."}`)

	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 0.5); err == nil {
		t.Fatal("a refused transfer was taken as done")
	}
}
