// What the private integration test reads of a symbol's margin settings. It has
// no build tag, so that its reading of the reply is tested here, against a canned
// one.

package binance

import (
	"context"
	"fmt"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// PositionSettings is the margin mode and leverage a position is held at. The
// position states the mode but, in the version of the endpoint CCXT reads, no
// leverage, which the symbol's configuration has (issue #73).
func (c *Client) PositionSettings(_ context.Context, p base.ExchangePosition) (string, decimal.Decimal, error) {
	what := "binance fetch symbol config " + p.Symbol
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return "", decimal.Zero, fmt.Errorf("%s: %w", what, err)
	}
	id, err := ccxtutil.MarketID(c.api, p.Symbol)
	if err != nil {
		return "", decimal.Zero, fmt.Errorf("%s: %w", what, err)
	}
	res := <-c.api.FapiPrivateGetSymbolConfig(map[string]any{"symbol": id})
	if res.Err != nil {
		return "", decimal.Zero, fmt.Errorf("%s: %w", what, res.Err)
	}
	for _, row := range res.Value {
		fields, ok := row.(map[string]any)
		if !ok || fields["symbol"] != id {
			continue
		}
		leverage, err := decimal.NewFromString(fmt.Sprint(fields["leverage"]))
		if err != nil {
			return "", decimal.Zero, fmt.Errorf("%s: leverage %v: %w", what, fields["leverage"], err)
		}
		return p.MarginMode, leverage, nil
	}
	return "", decimal.Zero, fmt.Errorf("%s: the symbol is not listed", what)
}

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
