package gate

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

// WarmDepth loads the markets the book reads use, so that the first of them
// does not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("gate warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #175). A
// perpetual's book holds at most 300, which CCXT asks for when limit is larger,
// and its sizes are in contracts.
//
// The book's time is the venue's reply time ("current"), which CCXT cuts to the
// whole second, so the book reads up to a second older than it is.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	api, err := c.depthAPI.For(symbol)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("gate fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(limit)))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("gate fetch order book %s: %w", symbol, err)
	}
	return base.MapOrderBook(ob, symbol, time.Now().UTC()), nil
}
