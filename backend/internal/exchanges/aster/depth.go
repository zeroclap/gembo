package aster

import (
	"context"
	"fmt"
	"slices"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

var (
	_ base.DepthReader = (*Client)(nil)
	_ base.DepthWarmer = (*Client)(nil)
)

// depthLimits are the numbers of levels Aster's futures depth endpoint takes. It
// refuses any other (error -4021, checked with 7 and 200 on 2026-12-18).
var depthLimits = []int{5, 10, 20, 50, 100, 500, 1000}

// WarmDepth loads the markets the book reads use, so that the first of them does
// not have to (issue #176).
func (c *Client) WarmDepth() error {
	if _, err := c.depthAPI.For(""); err != nil {
		return fmt.Errorf("aster warm order books: %w", err)
	}
	return nil
}

// FetchOrderBook returns up to limit levels of a market's order book on each
// side: one public REST call, which needs no credentials (issue #175). A level's
// amount is in base units: Aster has no contract size, and its minimum order of
// BTC is 0.001.
func (c *Client) FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
	api, err := c.depthAPI.For(symbol)
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("aster fetch order book %s: %w", symbol, err)
	}
	ob, err := api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(depthLimit(limit))))
	if err != nil {
		return base.OrderBook{}, fmt.Errorf("aster fetch order book %s: %w", symbol, err)
	}
	book := base.MapOrderBook(ob, symbol, time.Now().UTC())
	book.Bids = book.Bids[:max(0, min(limit, len(book.Bids)))]
	book.Asks = book.Asks[:max(0, min(limit, len(book.Asks)))]
	return book, nil
}

// depthLimit is the smallest number Aster takes that holds the levels asked for,
// or its largest.
func depthLimit(levels int) int {
	i, _ := slices.BinarySearch(depthLimits, levels)
	return depthLimits[min(i, len(depthLimits)-1)]
}
