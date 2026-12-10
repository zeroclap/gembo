// What the private integration test reads of a symbol's margin settings. It has
// no build tag, so that settings_test.go tests its reading of the reply against a
// canned one, and .dockerignore keeps it in the image of the private tests.

package binance

import (
	"context"
	"fmt"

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
