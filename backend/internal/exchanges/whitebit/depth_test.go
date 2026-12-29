package whitebit

import (
	"context"
	"strconv"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const bookRoute = "GET whitebit.com/api/v4/public/orderbook/BTC_PERP"

// A book read asks for no more than the venue documents and is cut to what was
// asked for. A level's amount is in base units and the venue's time, in whole
// seconds, is on the book.
func TestFetchOrderBook(t *testing.T) {
	v := venue(t, listed("BTC_PERP", nil))
	v.Handle(bookRoute, func(r privatetest.Request) (int, string) {
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		var bids, asks [][2]string
		for i := range min(limit, depthMax) {
			bids = append(bids, [2]string{strconv.FormatFloat(45000-0.1*float64(i), 'f', 1, 64), "1.5"})
			asks = append(asks, [2]string{strconv.FormatFloat(45000.1+0.1*float64(i), 'f', 1, 64), "1.5"})
		}
		return 200, privatetest.Encode(t, map[string]any{"ticker_id": "BTC_PERP", "timestamp": time.Now().Unix(), "asks": asks, "bids": bids})
	})
	c := New(discardLogger())
	c.configure = func(api *ccxtpro.Whitebit) { v.Install(api) }
	if err := c.WarmDepth(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ levels, wantSent, wantGot int }{
		{0, 1, 0}, {5, 5, 5}, {50, 50, 50}, {100, 100, 100}, {500, 100, 100},
	} {
		v.Forget()
		book, err := c.FetchOrderBook(context.Background(), btc, tc.levels)
		if err != nil {
			t.Fatalf("%d levels: %v", tc.levels, err)
		}
		if got := v.Only(bookRoute).Query.Get("limit"); got != strconv.Itoa(tc.wantSent) {
			t.Errorf("%d levels: asked for %s, want %d", tc.levels, got, tc.wantSent)
		}
		if len(book.Bids) != tc.wantGot || len(book.Asks) != tc.wantGot {
			t.Errorf("%d levels: %d bids and %d asks, want %d each", tc.levels, len(book.Bids), len(book.Asks), tc.wantGot)
		}
		if book.Symbol != btc || book.SourceTime.IsZero() || time.Since(book.SourceTime) > 10*time.Second {
			t.Errorf("%d levels: book of %q at %v, want the venue's time on it", tc.levels, book.Symbol, book.SourceTime)
		}
		if tc.wantGot > 0 && (book.Bids[0].Amount.String() != "1.5" || !book.Bids[0].Price.LessThan(book.Asks[0].Price)) {
			t.Errorf("%d levels: best %v / %v", tc.levels, book.Bids[0], book.Asks[0])
		}
	}
}
