package hyperliquid

import (
	"context"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// TradedOn reports whether a contract was traded in the 24 hours before at. The
// venue does not say when it listed a contract; the private test suites, which
// trade none that is new, ask this instead. A candle alone says nothing: the venue
// serves some from before it listed the contract, with no trade in them.
func (c *Client) TradedOn(ctx context.Context, symbol string, at time.Time) (bool, error) {
	k, err := c.contractOf(symbol)
	if err != nil {
		return false, fmt.Errorf("hyperliquid candles %s: %w", symbol, err)
	}
	candles, err := ccxtutil.WatchWithContext(ctx, func() ([]struct {
		Trades *int64 `json:"n"`
	}, error) {
		var out []struct {
			Trades *int64 `json:"n"`
		}
		err := c.postInfoWith("candleSnapshot", map[string]any{"req": map[string]any{
			"coin": k.coin, "interval": "1h", "startTime": at.Add(-24 * time.Hour).UnixMilli(), "endTime": at.UnixMilli(),
		}}, &out)
		return out, err
	})
	if err != nil {
		return false, fmt.Errorf("hyperliquid candles %s: %w", symbol, err)
	}
	for _, candle := range candles {
		if candle.Trades == nil {
			return false, fmt.Errorf("hyperliquid candles %s: %w: a candle states no trades", symbol, errUnreadable)
		}
		if *candle.Trades > 0 {
			return true, nil
		}
	}
	return false, nil
}
