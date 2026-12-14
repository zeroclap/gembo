package binance

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	btc = "BTC/USDT:USDT"
	eth = "ETH/USDT:USDT"
)

// fakeBooks stands in for CCXT's bidsasks cache.
type fakeBooks struct {
	mu sync.Mutex
	m  map[string]any
}

func (f *fakeBooks) Load(symbol any) (any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[symbol.(string)]
	return v, ok
}

// setSized is set with the sizes at the bid and ask, in contracts.
func (f *fakeBooks) setSized(symbol string, millis int64, bid, bidVolume, ask, askVolume float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[symbol] = map[string]any{
		"symbol": symbol, "timestamp": millis, "bid": bid, "bidVolume": bidVolume, "ask": ask, "askVolume": askVolume,
	}
}

// set stores a book as CCXT parses one: a new map per frame.
func (f *fakeBooks) set(symbol string, millis int64, bid, ask float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[symbol] = map[string]any{"symbol": symbol, "timestamp": millis, "bid": bid, "ask": ask}
}

type mergeRun struct {
	books   *fakeBooks
	tickers chan ccxt.Tickers
	done    chan struct{} // closes the book stream
	out     chan domain.Ticker
}

// startMerge runs mergeTickerStreams inside the synctest bubble of t and stops
// it when the test function returns.
func startMerge(t *testing.T, ctx context.Context, buffer int, symbols ...string) mergeRun {
	t.Helper()
	r := mergeRun{
		books:   &fakeBooks{m: map[string]any{}},
		tickers: make(chan ccxt.Tickers),
		done:    make(chan struct{}),
		out:     make(chan domain.Ticker, buffer),
	}
	c := &Client{books: r.books}
	go func() {
		defer close(r.out)
		c.mergeTickerStreams(ctx, symbols, r.tickers, r.done, r.out)
	}()
	return r
}

// sweep waits for the next book sweep to run to completion.
func sweep() {
	time.Sleep(bookSweepInterval) // fake time inside the bubble
	synctest.Wait()
}

func (r mergeRun) price(symbol string, last, percentage float64) {
	r.tickers <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{
		symbol: {Symbol: &symbol, Last: &last, Percentage: &percentage},
	}}
	synctest.Wait()
}

// drain returns what has been emitted so far.
func (r mergeRun) drain() []domain.Ticker {
	var got []domain.Ticker
	for {
		select {
		case t := <-r.out:
			got = append(got, t)
		default:
			return got
		}
	}
}

func TestMergePublishesNothingBeforeTheBook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc)

		r.price(btc, 100.5, -1.5)
		sweep()
		if got := r.drain(); len(got) != 0 {
			t.Fatalf("a price without a book was published: %+v", got)
		}

		r.books.set(btc, 1000, 100, 101)
		sweep()
		got := r.drain()
		if len(got) != 1 {
			t.Fatalf("published %d tickers after the book, want 1", len(got))
		}
		// The price that arrived first is not lost.
		if q := got[0]; q.Bid.String() != "100" || q.Ask.String() != "101" || q.Price.String() != "100.5" ||
			!q.Change24h.Valid || q.Change24h.Decimal.String() != "-1.5" || q.SourceTime.UnixMilli() != 1000 {
			t.Errorf("ticker = %+v", q)
		}

		r.price(btc, 100.7, -1.3)
		got = r.drain()
		if len(got) != 1 || got[0].Price.String() != "100.7" || got[0].Bid.String() != "100" || got[0].SourceTime.UnixMilli() != 1000 {
			t.Errorf("price update after the book = %+v", got)
		}
	})
}

func TestMergePublishesEachChangedBookOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc, eth)
		r.books.set(btc, 1000, 100, 101)

		sweep()
		sweep()
		sweep()
		if got := r.drain(); len(got) != 1 || got[0].Symbol != btc {
			t.Fatalf("an unchanged book must be published once, got %+v", got)
		}

		// The same prices at a later exchange time are a newer quote.
		r.books.set(btc, 2000, 100, 101)
		sweep()
		if got := r.drain(); len(got) != 1 || got[0].SourceTime.UnixMilli() != 2000 {
			t.Fatalf("a re-stamped book = %+v", got)
		}
		// Two books within one millisecond differ only in their prices.
		r.books.set(btc, 2000, 100.1, 101)
		sweep()
		if got := r.drain(); len(got) != 1 || got[0].Bid.String() != "100.1" {
			t.Fatalf("a changed bid = %+v", got)
		}
		r.books.set(btc, 2000, 100.1, 100.9)
		r.books.set(eth, 2000, 10, 11)
		sweep()
		got := r.drain()
		if len(got) != 2 || got[0].Ask.String() != "100.9" || got[1].Symbol != eth {
			t.Fatalf("a changed ask and a first book = %+v", got)
		}
	})
}

func TestMergeEmitsOnlyRequestedSymbols(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc)
		r.books.set(btc, 1000, 100, 101)
		r.books.set(eth, 1000, 10, 11) // the all-symbols stream carries it too
		sweep()
		r.price(eth, 10.5, 1)

		if got := r.drain(); len(got) != 1 || got[0].Symbol != btc {
			t.Fatalf("emitted %+v, want only %s", got, btc)
		}
	})
}

// A consumer that stalls must resume with the newest book, not a backlog.
func TestMergeSlowConsumerGetsTheNewestBook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 0, btc)

		r.books.set(btc, 1000, 100, 101)
		sweep() // blocks sending the first book
		for ms := int64(2000); ms <= 9000; ms += 1000 {
			r.books.set(btc, ms, 100, 101)
			sweep()
		}

		if first := <-r.out; first.SourceTime.UnixMilli() != 1000 {
			t.Fatalf("first = %d, want the book that was being sent", first.SourceTime.UnixMilli())
		}
		if next := <-r.out; next.SourceTime.UnixMilli() != 9000 {
			t.Fatalf("next = %d, want the newest book (9000)", next.SourceTime.UnixMilli())
		}
	})
}

func TestMergeReturns(t *testing.T) {
	t.Run("when both streams end", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := startMerge(t, t.Context(), 1, btc)
			close(r.tickers)
			close(r.done)
			if _, ok := <-r.out; ok {
				t.Fatal("unexpected ticker")
			}
		})
	})
	t.Run("when cancelled while the consumer is stalled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			r := startMerge(t, ctx, 0, btc)
			r.books.set(btc, 1000, 100, 101)
			sweep()
			cancel()
			synctest.Wait()
			if _, ok := <-r.out; ok {
				t.Fatal("the merge did not stop")
			}
		})
	})
}

// A book whose sizes alone changed is published again, and a price update keeps
// them (issue #174).
func TestMergePublishesTheSizesOfTheBook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		books := &fakeBooks{m: map[string]any{}}
		c := &Client{books: books}
		if err := c.markets.Load(func(...any) (map[string]ccxt.MarketInterface, error) {
			return map[string]ccxt.MarketInterface{btc: {ContractSize: new(1.0)}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		r := mergeRun{books: books, tickers: make(chan ccxt.Tickers), done: make(chan struct{}), out: make(chan domain.Ticker, 16)}
		go c.mergeTickerStreams(ctx, []string{btc}, r.tickers, r.done, r.out)

		sizes := func(want ...string) {
			t.Helper()
			got := r.drain()
			if len(got) != 1 || !got[0].BidQty.Valid || !got[0].AskQty.Valid ||
				got[0].BidQty.Decimal.String() != want[0] || got[0].AskQty.Decimal.String() != want[1] {
				t.Fatalf("published %+v, want one ticker with sizes %v", got, want)
			}
		}
		books.setSized(btc, 1000, 100, 10.599, 101, 0.983)
		sweep()
		sizes("10.599", "0.983")
		r.price(btc, 100.5, 1)
		sizes("10.599", "0.983")
		books.setSized(btc, 1000, 100, 2, 101, 0.983)
		sweep()
		sizes("2", "0.983")
	})
}
