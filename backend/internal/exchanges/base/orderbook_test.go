package base

import (
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

func TestMapOrderBookDropsLevelsThatAreNotAPriceAndASize(t *testing.T) {
	ob := MapOrderBook(ccxt.OrderBook{
		Bids: [][]float64{{100, 2}, {99.5, 0}, {99}, {98, 1}},
		Asks: [][]float64{{100.5, 3}, {-1, 1}, {101, 4}},
	}, "BTC/USDT:USDT")
	if len(ob.Bids) != 2 || len(ob.Asks) != 2 {
		t.Fatalf("got %d bids and %d asks, want 2 and 2", len(ob.Bids), len(ob.Asks))
	}
	if ob.Bids[1].Price.String() != "98" || ob.Asks[1].Amount.String() != "4" || ob.Symbol != "BTC/USDT:USDT" {
		t.Errorf("got %+v", ob)
	}
	if err := ob.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestOrderBookValidate(t *testing.T) {
	good := MapOrderBook(ccxt.OrderBook{
		Bids: [][]float64{{100, 1}, {99, 1}}, Asks: [][]float64{{101, 1}, {102, 1}},
	}, "X")
	for name, tc := range map[string]struct {
		book OrderBook
		want bool // true when it must be refused
	}{
		"good":            {good, false},
		"no bids":         {OrderBook{Asks: good.Asks}, true},
		"no asks":         {OrderBook{Bids: good.Bids}, true},
		"crossed":         {MapOrderBook(ccxt.OrderBook{Bids: [][]float64{{101, 1}}, Asks: [][]float64{{101, 1}}}, "X"), true},
		"bids rising":     {MapOrderBook(ccxt.OrderBook{Bids: [][]float64{{99, 1}, {100, 1}}, Asks: [][]float64{{101, 1}}}, "X"), true},
		"asks not rising": {MapOrderBook(ccxt.OrderBook{Bids: [][]float64{{100, 1}}, Asks: [][]float64{{102, 1}, {102, 1}}}, "X"), true},
	} {
		if err := tc.book.Validate(); (err != nil) != tc.want {
			t.Errorf("%s: got %v, want refused=%v", name, err, tc.want)
		}
	}
}
