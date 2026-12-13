package venuetest

import (
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	// BookLevels is how many levels a side each venue's recorded order book is
	// read with: what depth at size is worked out from (issue #175).
	BookLevels = 50

	// minBookLevels is what a book of BTC or ETH holds on each side at least.
	minBookLevels = 5
)

// ValidateOrderBook asserts what an order book of one of Symbols, just read,
// must be: both sides, best first and not crossed, with more than the top of
// the book to walk, and the venue's time, recent by the default quote-quality
// thresholds (issue #175). Those markets are busy, so their books are fresh;
// a quiet market's book can rightly be older.
func ValidateOrderBook(book base.OrderBook, symbol string, now time.Time) error {
	if book.Symbol != symbol {
		return fmt.Errorf("order book: symbol = %q, want %q", book.Symbol, symbol)
	}
	if err := book.CheckUsable(now, domain.DefaultQualityPolicy()); err != nil {
		return fmt.Errorf("order book %s: %w (venue time %s)", symbol, err, book.SourceTime.Format(time.RFC3339Nano))
	}
	if book.ReceivedAt.IsZero() {
		return fmt.Errorf("order book %s: no received time", symbol)
	}
	if len(book.Bids) < minBookLevels || len(book.Asks) < minBookLevels {
		return fmt.Errorf("order book %s: %d bids and %d asks, want at least %d of each",
			symbol, len(book.Bids), len(book.Asks), minBookLevels)
	}
	return nil
}
