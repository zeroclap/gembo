// PositionSettings against a canned reply.

package bybit

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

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
