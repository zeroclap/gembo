package kucoin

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

// bookDepths are the only numbers of levels KuCoin's book call takes
// (level2/depth20 and level2/depth100), in order.
var bookDepths = []int{20, 100}

// WarmDepth loads the markets the book reads use, so that the first of them
// does not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("kucoin warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #175). KuCoin
// serves 20 or 100 levels, so the smaller that holds limit is asked for and the
// book is cut to limit; more than 100 gets 100. Its sizes are in contracts.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	api, err := c.depthAPI.For(symbol)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("kucoin fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(bookDepth(limit))))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("kucoin fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:min(len(book.Bids), max(limit, 0))]
	book.Asks = book.Asks[:min(len(book.Asks), max(limit, 0))]
	return book, nil
}

// bookDepth is the number of levels to ask KuCoin for to get limit.
func bookDepth(limit int) int {
	for _, d := range bookDepths {
		if limit <= d {
			return d
		}
	}
	return bookDepths[len(bookDepths)-1]
}
