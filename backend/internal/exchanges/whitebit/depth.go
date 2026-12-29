package whitebit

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

// depthMax is the most levels WhiteBIT's order book endpoint documents. It
// answers a larger number with about as many (observed 2026-12-29).
const depthMax = 100

// WarmDepth loads the markets the book reads use, so that the first of them does
// not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("whitebit warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #175). A level's
// amount is in base units, since a contract is one unit of the base asset. The
// venue's timestamp is in whole seconds and is that of its reply, not of the
// book's last change, so a book is at most about a second older than it says.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	api, err := c.depthAPI.For(symbol)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("whitebit fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(min(max(limit, 1), depthMax))))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("whitebit fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:max(0, min(limit, len(book.Bids)))]
	book.Asks = book.Asks[:max(0, min(limit, len(book.Asks)))]
	return book, nil
}
