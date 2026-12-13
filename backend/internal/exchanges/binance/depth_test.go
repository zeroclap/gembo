package binance

import (
	"context"
	"strconv"
	"testing"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// Binance's depth endpoint takes a few fixed sizes and refuses any other, so the
// adapter asks for the next one up and gives back no more than was asked for.
func TestFetchOrderBookAsksForASizeBinanceTakes(t *testing.T) {
	const route = "GET fapi.binance.com/fapi/v1/depth"
	// More levels than most cases ask for, best price first.
	const held = 600
	var bids, asks [][]string
	for i := range held {
		bids = append(bids, []string{strconv.Itoa(95000 - i), "1"})
		asks = append(asks, []string{strconv.Itoa(95001 + i), "1"})
	}

	for _, tc := range []struct{ asked, sent, got int }{
		{1, 5, 1},
		{5, 5, 5},
		{25, 50, 25},
		{100, 100, 100},
		{200, 500, 200}, // what the private e2e asks for
		{1000, 1000, held},
		{5000, 1000, held},
	} {
		t.Run(strconv.Itoa(tc.asked), func(t *testing.T) {
			c, v := privateClient(t)
			// Books are read with an instance of their own.
			c.configure = func(api *ccxtpro.Binance) { v.Install(api) }
			v.Reply(route, 200, privatetest.Encode(t, map[string]any{"lastUpdateId": 1, "bids": bids, "asks": asks}))

			ob, err := c.FetchOrderBook(context.Background(), btc, tc.asked)
			if err != nil {
				t.Fatal(err)
			}
			if got := v.Only(route).Query.Get("limit"); got != strconv.Itoa(tc.sent) {
				t.Errorf("limit sent = %s, want %d", got, tc.sent)
			}
			if len(ob.Bids) != tc.got || len(ob.Asks) != tc.got {
				t.Fatalf("got %d bids and %d asks, want %d of each", len(ob.Bids), len(ob.Asks), tc.got)
			}
			if ob.Bids[0].Price.String() != "95000" || ob.Asks[0].Price.String() != "95001" {
				t.Errorf("best bid %s, best ask %s", ob.Bids[0].Price, ob.Asks[0].Price)
			}
		})
	}
}
