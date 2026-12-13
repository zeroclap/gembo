package base

import (
	"context"
	"errors"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/depth"
)

// BookLevel is one price level of an order book: the price, and the size resting
// at it in contracts, as order amounts are.
type BookLevel = depth.Level

// OrderBook is the resting orders of one market, best price first on each side.
type OrderBook struct {
	Symbol string      `json:"symbol"`
	Bids   []BookLevel `json:"bids"` // highest price first
	Asks   []BookLevel `json:"asks"` // lowest price first

	// SourceTime is the venue's time on the book, zero when it sent none, and
	// ReceivedAt when the reply was read here (issue #175). What the venue's
	// time means differs: Binance's and Bybit's can be that of the book's last
	// change rather than of the reply.
	SourceTime time.Time `json:"source_time"`
	ReceivedAt time.Time `json:"received_at"`
}

// Depth is the book as internal/pkg/depth walks it. contractSize is the base
// units in one contract of the market.
func (b OrderBook) Depth(contractSize decimal.Decimal) depth.Book {
	return depth.Book{Bids: b.Bids, Asks: b.Asks, ContractSize: contractSize}
}

// DepthReader is a public adapter that can read a market's order book: one REST
// call. The private e2e uses it to see how much rests near the best price before
// it sends an order (issue #74). It needs no credentials.
type DepthReader interface {
	// FetchOrderBook returns up to limit levels on each side.
	FetchOrderBook(ctx context.Context, symbol string, limit int) (OrderBook, error)
}

// DepthWarmer is a DepthReader that can load what its reads need ahead of the
// first one.
type DepthWarmer interface {
	// WarmDepth loads the venue's market list for the book reads. It is one
	// slow call: Gate's takes seconds.
	WarmDepth() error
}

// MapOrderBook converts a CCXT order book that was received at receivedAt. A
// level that is not a price and a positive size is dropped: it says nothing
// about what rests there.
func MapOrderBook(ob ccxt.OrderBook, symbol string, receivedAt time.Time) OrderBook {
	return OrderBook{
		Symbol:     symbol,
		Bids:       mapLevels(ob.Bids),
		Asks:       mapLevels(ob.Asks),
		SourceTime: ccxtutil.MillisToTime(ob.Timestamp),
		ReceivedAt: receivedAt,
	}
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
// is not below the best ask. It says nothing about the book's age.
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

// CheckUsable returns nil if the book passes Validate and, at now, is fresh
// enough to size an order by: it carries the venue's time, that time is no older
// than p.MaxBookAge, and no more than p.MaxFutureSkew ahead. The errors for
// the time are domain.ErrMissingSource, ErrStaleQuote and ErrSourceInFuture, as
// for a ticker.
func (b OrderBook) CheckUsable(now time.Time, p domain.QualityPolicy) error {
	if err := b.Validate(); err != nil {
		return err
	}
	switch age := now.Sub(b.SourceTime); {
	case b.SourceTime.IsZero():
		return domain.ErrMissingSource
	case b.SourceTime.After(now.Add(p.MaxFutureSkew)):
		return domain.ErrSourceInFuture
	case age > p.MaxBookAge:
		return fmt.Errorf("%w: the book is %s old, the limit is %s",
			domain.ErrStaleQuote, age.Round(time.Millisecond), p.MaxBookAge)
	}
	return nil
}
