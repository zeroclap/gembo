// What the private integration test reads of the account's margin settings. It
// has no build tag, so that settings_test.go tests its reading of the reply
// against a canned one, and .dockerignore keeps it in the image of the private
// tests.

package bybit

import (
	"context"
	"fmt"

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
