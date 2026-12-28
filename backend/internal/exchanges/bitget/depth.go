package bitget

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

var (
	_ base.DepthReader = (*Client)(nil)
	_ base.DepthWarmer = (*Client)(nil)
)

// bookDepths are the numbers of levels Bitget's merge-depth call takes, in
// order. It also takes "max".
var bookDepths = []int{1, 5, 15, 50}

// WarmDepth loads the markets the book reads use, so that the first of them
// does not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("bitget warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #175). Bitget
// serves 1, 5, 15 or 50 levels, so the smallest that holds limit is asked for,
// and "max" over 50, and the book is cut to limit.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	api, err := c.depthAPI.For(symbol)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("bitget fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(symbol, bookOptions(limit)...)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("bitget fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:min(len(book.Bids), max(limit, 0))]
	book.Asks = book.Asks[:min(len(book.Asks), max(limit, 0))]
	return book, nil
}

// bookOptions ask Bitget for at least limit levels, or for all it serves.
func bookOptions(limit int) []ccxt.FetchOrderBookOptions {
	for _, d := range bookDepths {
		if limit <= d {
			return []ccxt.FetchOrderBookOptions{ccxt.WithFetchOrderBookLimit(int64(d))}
		}
	}
	// CCXT takes only a number as the limit; a parameter overrides it.
	return []ccxt.FetchOrderBookOptions{ccxt.WithFetchOrderBookParams(map[string]any{"limit": "max"})}
}
