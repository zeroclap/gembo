package aster

import (
	"context"
	"strconv"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

func TestDepthLimit(t *testing.T) {
	// Aster refuses any number of levels but these (-4021, seen for 7 and 200).
	for levels, want := range map[int]int{
		-1: 5, 0: 5, 1: 5, 5: 5, 6: 10, 7: 10, 10: 10, 11: 20, 20: 20, 21: 50, 50: 50,
		51: 100, 100: 100, 101: 500, 200: 500, 500: 500, 501: 1000, 1000: 1000, 5000: 1000,
	} {
		if got := depthLimit(levels); got != want {
			t.Errorf("depthLimit(%d) = %d, want %d", levels, got, want)
		}
	}
}

// depthClient is a client of a fake venue whose book holds 1,000 levels at 1
// unit each and is refused any number of levels Aster does not take.
func depthClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := recordedVenue(t)
	v.Handle("GET fapi.asterdex.com/fapi/v3/depth", func(r privatetest.Request) (int, string) {
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		if _, ok := map[int]bool{5: true, 10: true, 20: true, 50: true, 100: true, 500: true, 1000: true}[limit]; !ok {
			return 400, `{"code":-4021,"msg":"` + r.Query.Get("limit") + ` is not valid depth limit"}`
		}
		now := time.Now().UnixMilli()
		var bids, asks [][2]string
		for i := range limit {
			bids = append(bids, [2]string{strconv.FormatFloat(45000-0.1*float64(i), 'f', 1, 64), "1"})
			asks = append(asks, [2]string{strconv.FormatFloat(45000.1+0.1*float64(i), 'f', 1, 64), "1"})
		}
		return 200, privatetest.Encode(t, map[string]any{"lastUpdateId": 1, "E": now, "T": now, "bids": bids, "asks": asks})
	})
	c := New(discardLogger())
	c.configure = func(api *ccxtpro.Aster) { v.Install(api) }
	return c, v
}

// A book read asks for the smallest number of levels Aster takes that holds what
// was asked for, and is cut to what was asked for.
func TestFetchOrderBookAsksForALimitAsterTakes(t *testing.T) {
	c, v := depthClient(t)
	if err := c.WarmDepth(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ levels, wantSent int }{{5, 5}, {7, 10}, {50, 50}, {51, 100}, {200, 500}, {5000, 1000}} {
		v.Forget()
		book, err := c.FetchOrderBook(context.Background(), btc, tc.levels)
		if err != nil {
			t.Fatalf("%d levels: %v", tc.levels, err)
		}
		if got := v.Only("GET fapi.asterdex.com/fapi/v3/depth").Query.Get("limit"); got != strconv.Itoa(tc.wantSent) {
			t.Errorf("%d levels: asked for %s, want %d", tc.levels, got, tc.wantSent)
		}
		if want := min(tc.levels, 1000); len(book.Bids) != want || len(book.Asks) != want {
			t.Errorf("%d levels: %d bids and %d asks, want %d each", tc.levels, len(book.Bids), len(book.Asks), want)
		}
		if book.Symbol != btc || book.SourceTime.IsZero() {
			t.Errorf("%d levels: book of %q at %v, want the venue's time on it", tc.levels, book.Symbol, book.SourceTime)
		}
		if !book.Bids[0].Price.LessThan(book.Asks[0].Price) {
			t.Errorf("%d levels: best bid %s is not below best ask %s", tc.levels, book.Bids[0].Price, book.Asks[0].Price)
		}
		if book.Bids[0].Amount.String() != "1" {
			t.Errorf("%d levels: amount %s, want the venue's 1 in base units", tc.levels, book.Bids[0].Amount)
		}
	}
}

func TestFetchOrderBookOfAnUnlistedContractIsAnError(t *testing.T) {
	c, _ := depthClient(t)
	if _, err := c.FetchOrderBook(context.Background(), "NOSUCH/USDT:USDT", 5); err == nil {
		t.Error("an unlisted contract: no error")
	}
}
