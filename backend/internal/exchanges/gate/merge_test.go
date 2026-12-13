package gate

import (
	"context"
	"testing"
	"testing/synctest"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

// Gate sends a book only when it changes, so a contract can have a price long
// before it has a quote (issue #31).
func TestMergePublishesNothingBeforeTheBook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const symbol = "BTC/USDT:USDT"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		prices, books := make(chan ccxt.Tickers), make(chan ccxt.Tickers)
		out := make(chan domain.Ticker, 16)
		go (&Client{}).mergeTickerStreams(ctx, prices, books, out)

		send := func(ch chan<- ccxt.Tickers, ticker ccxt.Ticker) {
			ticker.Symbol = new(symbol)
			ch <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: ticker}}
			synctest.Wait()
		}

		send(prices, ccxt.Ticker{Last: new(100.5), Percentage: new(-1.5)})
		if len(out) != 0 {
			t.Fatalf("a price without a book was published: %+v", <-out)
		}

		send(books, ccxt.Ticker{Timestamp: new(int64(1000)), Bid: new(100.0), Ask: new(101.0)})
		if len(out) != 1 {
			t.Fatalf("published %d tickers after the book, want 1", len(out))
		}
		if q := <-out; q.Bid.String() != "100" || q.Price.String() != "100.5" ||
			!q.Change24h.Valid || q.Change24h.Decimal.String() != "-1.5" {
			t.Errorf("ticker = %+v", q)
		}

		send(prices, ccxt.Ticker{Last: new(100.7), Percentage: new(-1.3)})
		if len(out) != 1 {
			t.Fatalf("published %d tickers after a price update, want 1", len(out))
		}
		if q := <-out; q.Price.String() != "100.7" || q.Bid.String() != "100" || q.SourceTime.UnixMilli() != 1000 {
			t.Errorf("ticker = %+v", q)
		}

		// A book with one empty side is what Gate itself shows.
		send(books, ccxt.Ticker{Timestamp: new(int64(2000)), Bid: new(100.0)})
		if len(out) != 1 {
			t.Fatalf("a one-sided book was not published")
		}
	})
}

// Gate states sizes in contracts, 0.0001 BTC each: the book's are published in
// base units, and a price update keeps them (issue #174).
func TestMergePublishesSizesInBaseUnits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const symbol = "BTC/USDT:USDT"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		c := &Client{}
		if err := c.markets.Load(func(...any) (map[string]ccxt.MarketInterface, error) {
			return map[string]ccxt.MarketInterface{symbol: {ContractSize: new(0.0001)}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		prices, books := make(chan ccxt.Tickers), make(chan ccxt.Tickers)
		out := make(chan domain.Ticker, 16)
		go c.mergeTickerStreams(ctx, prices, books, out)

		send := func(ch chan<- ccxt.Tickers, ticker ccxt.Ticker) domain.Ticker {
			ticker.Symbol = new(symbol)
			ch <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: ticker}}
			synctest.Wait()
			if len(out) != 1 {
				t.Fatalf("published %d tickers, want 1", len(out))
			}
			return <-out
		}
		check := func(got domain.Ticker) {
			t.Helper()
			if !got.BidQty.Valid || !got.AskQty.Valid ||
				got.BidQty.Decimal.String() != "0.0266" || got.AskQty.Decimal.String() != "1.5219" {
				t.Errorf("bid_qty %v, ask_qty %v; want 0.0266 and 1.5219", got.BidQty, got.AskQty)
			}
		}

		check(send(books, ccxt.Ticker{
			Timestamp: new(int64(1000)), Bid: new(47800.0), BidVolume: new(266.0), Ask: new(47800.1), AskVolume: new(15219.0),
		}))
		check(send(prices, ccxt.Ticker{Last: new(47800.1)}))

		// A book that states no size leaves none of the last one's.
		if got := send(books, ccxt.Ticker{Timestamp: new(int64(2000)), Bid: new(47799.0), Ask: new(47800.1)}); got.BidQty.Valid || got.AskQty.Valid {
			t.Errorf("bid_qty %v, ask_qty %v; want null", got.BidQty, got.AskQty)
		}
	})
}
