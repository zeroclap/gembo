package htx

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

// shallowLevels is how many levels a side a book of type step6 holds. step0 holds
// 150. Those two are the ones whose prices are not merged.
const shallowLevels = 20

// WarmDepth loads the markets the book reads use, so that the first of them
// does not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("htx warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #175). HTX serves
// 20 or 150 levels, so the smaller that holds limit is asked for and the book is
// cut to limit; more than 150 gets 150. Its sizes are in contracts.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	api, err := c.depthAPI.For(symbol)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("htx fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookParams(map[string]any{"type": bookType(limit)}))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("htx fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:min(len(book.Bids), max(limit, 0))]
	book.Asks = book.Asks[:min(len(book.Asks), max(limit, 0))]
	return book, nil
}

// bookType is HTX's name for the smallest unmerged book that holds limit levels.
func bookType(limit int) string {
	if limit <= shallowLevels {
		return "step6"
	}
	return "step0"
}
