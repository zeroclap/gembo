package hyperliquid

import (
	"context"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

var (
	_ base.DepthReader = (*Client)(nil)
	_ base.DepthWarmer = (*Client)(nil)
)

// WarmDepth loads the markets the book reads use, so that the first of them does
// not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("hyperliquid warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one l2Book request, which needs no credentials (issue #175). A level's
// amount is in base units: Hyperliquid has no contract size, and its sizes are
// in the coin. The venue takes no number of levels and returns at most 20 a
// side, so a size those do not hold has no price.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	venue, ok := ccxtutil.VenueSymbol(exchangeID, symbol)
	if !ok {
		return base.OrderBook{}, fmt.Errorf("hyperliquid fetch order book %s: no contract of that name", symbol)
	}
	api, err := c.depthAPI.For(venue)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("hyperliquid fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(venue)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("hyperliquid fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:max(0, min(limit, len(book.Bids)))]
	book.Asks = book.Asks[:max(0, min(limit, len(book.Asks)))]
	return book, nil
}
