// PositionSettings against a canned reply.

package binance

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

func TestPositionSettings(t *testing.T) {
	const route = "GET fapi.binance.com/fapi/v1/symbolConfig"
	held := base.ExchangePosition{Symbol: btc, MarginMode: "isolated"}

	c, v := privateClient(t)
	v.Reply(route, 200, `[{"symbol":"BTCUSDT","marginType":"ISOLATED","isAutoAddMargin":"false","leverage":2,"maxNotionalValue":"1000000"}]`)
	mode, leverage, err := c.PositionSettings(context.Background(), held)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "isolated" || !leverage.Equal(decimal.NewFromInt(2)) {
		t.Errorf("got %q at %s, want isolated at 2", mode, leverage)
	}
	if got := v.Only(route).Query.Get("symbol"); got != "BTCUSDT" {
		t.Errorf("symbol = %q, want BTCUSDT", got)
	}

	c, v = privateClient(t)
	v.Reply(route, 200, `[]`)
	if _, _, err := c.PositionSettings(context.Background(), held); err == nil {
		t.Error("a symbol that is not listed was read")
	}
}
