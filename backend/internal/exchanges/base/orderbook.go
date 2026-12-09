package base

import (
	"context"
	"errors"
	"fmt"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"
)

// BookLevel is one price level of an order book: the price, and the size resting
// at it in contracts, as order amounts are.
type BookLevel struct {
	Price  decimal.Decimal `json:"price"`
	Amount decimal.Decimal `json:"amount"`
}

// OrderBook is the resting orders of one market, best price first on each side.
type OrderBook struct {
	Symbol string      `json:"symbol"`
	Bids   []BookLevel `json:"bids"` // highest price first
	Asks   []BookLevel `json:"asks"` // lowest price first
}

// DepthReader is a public adapter that can read a market's order book: one REST
// call. The private e2e uses it to see how much rests near the best price before
// it sends an order (issue #74). It needs no credentials.
type DepthReader interface {
	// FetchOrderBook returns up to limit levels on each side.
	FetchOrderBook(ctx context.Context, symbol string, limit int) (OrderBook, error)
}

// MapOrderBook converts a CCXT order book. A level that is not a price and a
// positive size is dropped: it says nothing about what rests there.
func MapOrderBook(ob ccxt.OrderBook, symbol string) OrderBook {
	return OrderBook{Symbol: symbol, Bids: mapLevels(ob.Bids), Asks: mapLevels(ob.Asks)}
}

func mapLevels(rows [][]float64) []BookLevel {
	out := make([]BookLevel, 0, len(rows))
	for _, row := range rows {
		if len(row) < 2 || !(row[0] > 0) || !(row[1] > 0) {
			continue
		}
		out = append(out, BookLevel{Price: decimal.NewFromFloat(row[0]), Amount: decimal.NewFromFloat(row[1])})
	}
	return out
}

// Validate reports why the book cannot be relied on: a side with nothing on it,
// bids not falling or asks not rising from the best price, or a best bid that
// is not below the best ask.
func (b OrderBook) Validate() error {
	if len(b.Bids) == 0 || len(b.Asks) == 0 {
		return errors.New("a side of the order book is empty")
	}
	for i := 1; i < len(b.Bids); i++ {
		if !b.Bids[i].Price.LessThan(b.Bids[i-1].Price) {
			return fmt.Errorf("bids are not in falling order at level %d", i)
		}
	}
	for i := 1; i < len(b.Asks); i++ {
		if !b.Asks[i].Price.GreaterThan(b.Asks[i-1].Price) {
			return fmt.Errorf("asks are not in rising order at level %d", i)
		}
	}
	if !b.Bids[0].Price.LessThan(b.Asks[0].Price) {
		return fmt.Errorf("the best bid %s is not below the best ask %s", b.Bids[0].Price, b.Asks[0].Price)
	}
	return nil
}
