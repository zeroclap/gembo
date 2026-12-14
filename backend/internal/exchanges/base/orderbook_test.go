package base

import (
	"errors"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestMapOrderBookDropsLevelsThatAreNotAPriceAndASize(t *testing.T) {
	ob := MapOrderBook(ccxt.OrderBook{
		Bids: [][]float64{{100, 2}, {99.5, 0}, {99}, {98, 1}},
		Asks: [][]float64{{100.5, 3}, {-1, 1}, {101, 4}},
	}, "BTC/USDT:USDT", time.Now())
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

func TestMapOrderBookKeepsTheVenueAndReceivedTimes(t *testing.T) {
	received := time.Date(2026, 12, 13, 12, 0, 1, 0, time.UTC)
	millis := int64(1797163200123)
	ob := MapOrderBook(ccxt.OrderBook{Timestamp: &millis}, "X", received)
	if want := time.UnixMilli(millis).UTC(); !ob.SourceTime.Equal(want) || !ob.ReceivedAt.Equal(received) {
		t.Errorf("source %s received %s, want %s %s", ob.SourceTime, ob.ReceivedAt, want, received)
	}
	if ob := MapOrderBook(ccxt.OrderBook{}, "X", received); !ob.SourceTime.IsZero() {
		t.Errorf("a book without a timestamp has source time %s", ob.SourceTime)
	}
}

func goodBook() OrderBook {
	return MapOrderBook(ccxt.OrderBook{
		Bids: [][]float64{{100, 1}, {99, 1}}, Asks: [][]float64{{101, 1}, {102, 1}},
	}, "X", time.Now())
}

func TestOrderBookValidate(t *testing.T) {
	good := goodBook()
	bad := func(bids, asks [][]float64) OrderBook {
		return MapOrderBook(ccxt.OrderBook{Bids: bids, Asks: asks}, "X", time.Now())
	}
	for name, tc := range map[string]struct {
		book OrderBook
		want bool // true when it must be refused
	}{
		"good":            {good, false},
		"no bids":         {OrderBook{Asks: good.Asks}, true},
		"no asks":         {OrderBook{Bids: good.Bids}, true},
		"crossed":         {bad([][]float64{{101, 1}}, [][]float64{{101, 1}}), true},
		"bids rising":     {bad([][]float64{{99, 1}, {100, 1}}, [][]float64{{101, 1}}), true},
		"asks not rising": {bad([][]float64{{100, 1}}, [][]float64{{102, 1}, {102, 1}}), true},
	} {
		if err := tc.book.Validate(); (err != nil) != tc.want {
			t.Errorf("%s: got %v, want refused=%v", name, err, tc.want)
		}
	}
}

func TestOrderBookCheckUsable(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	// A book has its own age limit, longer than a quote's.
	policy := domain.QualityPolicy{MaxTickerAge: time.Second, MaxBookAge: 10 * time.Second, MaxFutureSkew: 2 * time.Second}
	at := func(source time.Time) OrderBook {
		b := goodBook()
		b.SourceTime = source
		return b
	}
	for name, tc := range map[string]struct {
		book OrderBook
		want error // nil when the book is usable
	}{
		"fresh":                   {at(now.Add(-time.Second)), nil},
		"as old as allowed":       {at(now.Add(-10 * time.Second)), nil},
		"older than allowed":      {at(now.Add(-10*time.Second - time.Millisecond)), domain.ErrStaleQuote},
		"as far ahead as allowed": {at(now.Add(2 * time.Second)), nil},
		"further ahead":           {at(now.Add(2*time.Second + time.Millisecond)), domain.ErrSourceInFuture},
		"no venue time":           {at(time.Time{}), domain.ErrMissingSource},
	} {
		if err := tc.book.CheckUsable(now, policy); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}

	// A fresh book that does not pass Validate is still refused.
	crossed := at(now)
	crossed.Bids = crossed.Asks
	if err := crossed.CheckUsable(now, policy); err == nil {
		t.Error("a crossed book is usable")
	}
}
