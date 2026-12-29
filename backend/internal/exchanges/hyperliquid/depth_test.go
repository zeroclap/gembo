package hyperliquid

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// depthVenue is a fake venue whose book holds 20 levels a side, the most the
// venue returns.
func depthVenue(t *testing.T) *infoVenue {
	t.Helper()
	v := newInfoVenue(t)
	v.handle("l2Book", func(body map[string]any) (int, string) {
		var bids, asks []string
		for i := range 20 {
			bids = append(bids, fmt.Sprintf(`{"px":"%d","sz":"1.5","n":1}`, 100000-i))
			asks = append(asks, fmt.Sprintf(`{"px":"%d","sz":"2.5","n":1}`, 100001+i))
		}
		return 200, fmt.Sprintf(`{"coin":%q,"time":%d,"levels":[[%s],[%s]]}`,
			body["coin"], time.Now().UnixMilli(), strings.Join(bids, ","), strings.Join(asks, ","))
	})
	return v
}

// A book is one l2Book request of the coin, cut to the levels asked for, with
// the venue's time and amounts in base units.
func TestFetchOrderBook(t *testing.T) {
	v := depthVenue(t)
	c := v.client()
	if err := c.WarmDepth(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ levels, want int }{{0, 0}, {5, 5}, {20, 20}, {50, 20}} {
		v.Forget()
		book, err := c.FetchOrderBook(context.Background(), btc, tc.levels)
		if err != nil {
			t.Fatalf("%d levels: %v", tc.levels, err)
		}
		sent := v.asked("")
		if len(sent) != 1 || sent[0]["type"] != "l2Book" || sent[0]["coin"] != "BTC" {
			t.Errorf("%d levels: asked %v, want one l2Book of BTC", tc.levels, sent)
		}
		if len(book.Bids) != tc.want || len(book.Asks) != tc.want {
			t.Errorf("%d levels: %d bids and %d asks, want %d each", tc.levels, len(book.Bids), len(book.Asks), tc.want)
		}
		if book.Symbol != btc || book.SourceTime.IsZero() {
			t.Errorf("%d levels: book of %q at %v", tc.levels, book.Symbol, book.SourceTime)
		}
		if tc.want > 0 && (book.Bids[0].Amount.String() != "1.5" || !book.Bids[0].Price.LessThan(book.Asks[0].Price)) {
			t.Errorf("%d levels: best bid %v ask %v", tc.levels, book.Bids[0], book.Asks[0])
		}
	}
}

// A contract Gembo names otherwise than the venue is read by the venue's name
// and returned under Gembo's.
func TestFetchOrderBookAsksForTheVenuesCoin(t *testing.T) {
	v := depthVenue(t)
	book, err := v.client().FetchOrderBook(context.Background(), pepe, 5)
	if err != nil {
		t.Fatal(err)
	}
	if sent := v.asked("l2Book"); len(sent) != 1 || sent[0]["coin"] != "kPEPE" || book.Symbol != pepe {
		t.Errorf("asked %v for the book of %q", sent, book.Symbol)
	}
}

func TestFetchOrderBookFailures(t *testing.T) {
	v := depthVenue(t)
	c := v.client()

	if _, err := c.FetchOrderBook(context.Background(), "NOSUCH/USDT:USDT", 5); err == nil {
		t.Error("an unlisted contract: no error")
	}
	if _, err := c.FetchOrderBook(context.Background(), "BTC/USDC:USDC", 5); err == nil {
		t.Error("CCXT's name of a contract priced in USDT: no error")
	}
	v.reply("l2Book", 502, `bad gateway`)
	if _, err := c.FetchOrderBook(context.Background(), btc, 5); err == nil {
		t.Error("a failed read: no error")
	}
}
