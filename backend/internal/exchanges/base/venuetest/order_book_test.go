package venuetest

import (
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

func TestValidateOrderBook(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	rows := func(from, step float64) [][]float64 {
		var out [][]float64
		for i := range 5 {
			out = append(out, []float64{from + float64(i)*step, 1})
		}
		return out
	}
	// good returns a fresh copy of a book that passes, changed by doctor.
	good := func(doctor func(*ccxt.OrderBook)) base.OrderBook {
		millis := now.Add(-time.Second).UnixMilli()
		raw := ccxt.OrderBook{Bids: rows(100, -1), Asks: rows(101, 1), Timestamp: &millis}
		doctor(&raw)
		return base.MapOrderBook(raw, "BTC/USDT:USDT", now)
	}
	stamped := func(at time.Time) func(*ccxt.OrderBook) {
		return func(ob *ccxt.OrderBook) {
			millis := at.UnixMilli()
			ob.Timestamp = &millis
		}
	}

	if err := ValidateOrderBook(good(func(*ccxt.OrderBook) {}), "BTC/USDT:USDT", now); err != nil {
		t.Fatalf("a good book: %v", err)
	}
	for name, doctor := range map[string]func(*ccxt.OrderBook){
		"no venue time": func(ob *ccxt.OrderBook) { ob.Timestamp = nil },
		"old":           stamped(now.Add(-2 * time.Minute)),
		"in the future": stamped(now.Add(time.Minute)),
		"no bids":       func(ob *ccxt.OrderBook) { ob.Bids = nil },
		"four asks":     func(ob *ccxt.OrderBook) { ob.Asks = ob.Asks[:4] },
		"crossed":       func(ob *ccxt.OrderBook) { ob.Bids[0][0] = 101 },
		"worst first":   func(ob *ccxt.OrderBook) { ob.Asks[0][0], ob.Asks[4][0] = ob.Asks[4][0], ob.Asks[0][0] },
	} {
		if err := ValidateOrderBook(good(doctor), "BTC/USDT:USDT", now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidateOrderBook(good(func(*ccxt.OrderBook) {}), "ETH/USDT:USDT", now); err == nil {
		t.Error("another symbol's book: accepted")
	}
}
