package bybit

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

var _ base.DepthReader = (*Client)(nil)

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #74).
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	ob, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(limit)))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("bybit fetch order book %s: %w", symbol, err)
	}
	return base.MapOrderBook(ob, symbol, time.Now().UTC()), nil
}
