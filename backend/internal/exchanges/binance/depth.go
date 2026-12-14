package binance

import (
	"context"
	"fmt"
	"slices"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

var _ base.DepthReader = (*Client)(nil)

// depthLimits are the numbers of levels Binance's futures depth endpoint takes.
// It refuses any other (error -4021).
var depthLimits = []int{5, 10, 20, 50, 100, 500, 1000}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #74).
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	ob, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(depthLimit(limit))))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("binance fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:max(0, min(limit, len(book.Bids)))]
	book.Asks = book.Asks[:max(0, min(limit, len(book.Asks)))]
	return book, nil
}

// depthLimit is the smallest number Binance takes that holds the levels asked
// for, or its largest.
func depthLimit(levels int) int {
	i, _ := slices.BinarySearch(depthLimits, levels)
	return depthLimits[min(i, len(depthLimits)-1)]
}
