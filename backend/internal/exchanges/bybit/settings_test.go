// What the private integration test reads of the account's margin settings. It
// has no build tag, so that its reading of the reply is tested here, against a
// canned one.

package bybit

import (
	"context"
	"fmt"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// PositionSettings is the margin mode and leverage a position is held at. A
// unified account's margin mode is the account's and its positions state none,
// so it is read from the account (issue #73).
func (c *Client) PositionSettings(_ context.Context, p base.ExchangePosition) (string, decimal.Decimal, error) {
	res := <-c.api.PrivateGetV5AccountInfo()
	if res.Err != nil {
		return "", decimal.Zero, fmt.Errorf("bybit fetch account info: %w", res.Err)
	}
	result, _ := res.Value["result"].(map[string]any)
	switch mode := fmt.Sprint(result["marginMode"]); mode {
	case "ISOLATED_MARGIN":
		return "isolated", p.Leverage, nil
	case "REGULAR_MARGIN":
		return "cross", p.Leverage, nil
	case "PORTFOLIO_MARGIN":
		return "portfolio", p.Leverage, nil
	default:
		return "", decimal.Zero, fmt.Errorf("bybit account info: margin mode %q", mode)
	}
}

func TestPositionSettings(t *testing.T) {
	for stated, want := range map[string]string{
		"ISOLATED_MARGIN":  "isolated",
		"REGULAR_MARGIN":   "cross",
		"PORTFOLIO_MARGIN": "portfolio",
		"SOMETHING_NEW":    "",
	} {
		t.Run(stated, func(t *testing.T) {
			c, v := privateClient(t)
			v.Reply(routeAccountInfo, 200, `{"retCode":0,"retMsg":"OK","result":{"marginMode":"`+stated+`"},"time":1700000000000}`)

			mode, leverage, err := c.PositionSettings(context.Background(), base.ExchangePosition{Leverage: decimal.NewFromInt(2)})
			if want == "" {
				if err == nil {
					t.Fatalf("margin mode %q was read as %q", stated, mode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode != want || !leverage.Equal(decimal.NewFromInt(2)) {
				t.Errorf("got %q at %s, want %q at 2", mode, leverage, want)
			}
		})
	}
}
