package binance

import (
	"context"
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

type mergeRun struct {
	client  *Client
	tickers chan ccxt.Tickers
	books   chan []bookUpdate
	out     chan domain.Ticker
}

// startMerge runs mergeTickerStreams inside the synctest bubble of t.
func startMerge(t *testing.T, ctx context.Context, buffer int, symbols ...string) mergeRun {
	t.Helper()
	r := mergeRun{
		client:  &Client{},
		tickers: make(chan ccxt.Tickers),
		books:   make(chan []bookUpdate),
		out:     make(chan domain.Ticker, buffer),
	}
	go func() {
		defer close(r.out)
		r.client.mergeTickerStreams(ctx, symbols, r.tickers, r.books, r.out)
	}()
	return r
}

func (r mergeRun) price(symbol string, last, percentage float64) {
	r.tickers <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{
		symbol: {Symbol: &symbol, Last: &last, Percentage: &percentage},
	}}
	synctest.Wait()
}

// book is sent as a connection hands it on: the unified symbol, the exchange's
// time, the best prices, and when it was read.
func (r mergeRun) book(symbol string, millis int64, bid, ask float64, at time.Time) {
	r.bookSized(symbol, millis, bid, 0, ask, 0, at)
}

func (r mergeRun) bookSized(symbol string, millis int64, bid, bidVolume, ask, askVolume float64, at time.Time) {
	b := ccxt.Ticker{Symbol: &symbol, Timestamp: &millis, Bid: &bid, Ask: &ask}
	if bidVolume != 0 {
		b.BidVolume, b.AskVolume = &bidVolume, &askVolume
	}
	r.books <- []bookUpdate{{book: b, at: at}}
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
		if got := r.drain(); len(got) != 0 {
			t.Fatalf("a price without a book was published: %+v", got)
		}

		r.book(btc, 1000, 100, 101, time.Now())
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

// A book is a real-time quote: each one is published, and the quote's time is the
// one the venue gave it.
func TestMergePublishesEachBook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc, eth)

		r.book(btc, 1000, 100, 101, time.Now())
		r.book(btc, 1001, 100, 101.5, time.Now())
		r.book(eth, 1002, 10, 11, time.Now())

		got := r.drain()
		if len(got) != 3 || got[0].Symbol != btc || got[1].Ask.String() != "101.5" || got[1].SourceTime.UnixMilli() != 1001 || got[2].Symbol != eth {
			t.Fatalf("published %+v, want each of the three books", got)
		}
	})
}

// The time a book was received is when the connection read it, which the merge
// does not delay by however long it took to reach it.
func TestMergeStampsABookWithWhenItWasRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc)

		read := time.Now()
		time.Sleep(3 * time.Second) // the books waited in the channel
		r.book(btc, 1000, 100, 101, read)

		got := r.drain()
		if len(got) != 1 || !got[0].ReceivedAt.Equal(read) || !got[0].QuoteReceivedAt.Equal(read) {
			t.Fatalf("received at %v, quote received at %v, want %v", got[0].ReceivedAt, got[0].QuoteReceivedAt, read)
		}
	})
}

func TestMergeEmitsOnlyRequestedSymbols(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc)
		r.book(btc, 1000, 100, 101, time.Now())
		r.book(eth, 1000, 10, 11, time.Now())
		r.price(eth, 10.5, 1) // the all-symbols price stream carries it

		if got := r.drain(); len(got) != 1 || got[0].Symbol != btc {
			t.Fatalf("emitted %+v, want only %s", got, btc)
		}
	})
}

func TestMergeReturns(t *testing.T) {
	t.Run("when both streams end", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := startMerge(t, t.Context(), 1, btc)
			close(r.tickers)
			close(r.books)
			if _, ok := <-r.out; ok {
				t.Fatal("unexpected ticker")
			}
		})
	})
	t.Run("when the prices end and the books go on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := startMerge(t, ctx, 4, btc)
			close(r.tickers)
			r.book(btc, 1000, 100, 101, time.Now())
			if got := r.drain(); len(got) != 1 {
				t.Fatalf("published %d tickers after the price stream ended, want 1", len(got))
			}
		})
	})
	t.Run("when cancelled while the consumer is stalled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			r := startMerge(t, ctx, 0, btc)
			r.books <- []bookUpdate{{book: ccxt.Ticker{Symbol: new(btc), Bid: new(100.0), Ask: new(101.0)}, at: time.Now()}}
			synctest.Wait()
			cancel()
			synctest.Wait()
			if _, ok := <-r.out; ok {
				t.Fatal("the merge did not stop")
			}
		})
	})
}

// A book carries the sizes at its bid and ask, and a price update keeps them
// (issue #174).
func TestMergePublishesTheSizesOfTheBook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := startMerge(t, ctx, 16, btc)
		if err := r.client.markets.Load(func(...any) (map[string]ccxt.MarketInterface, error) {
			return map[string]ccxt.MarketInterface{btc: {ContractSize: new(1.0)}}, nil
		}); err != nil {
			t.Fatal(err)
		}

		sizes := func(want ...string) {
			t.Helper()
			got := r.drain()
			if len(got) != 1 || !got[0].BidQty.Valid || !got[0].AskQty.Valid ||
				got[0].BidQty.Decimal.String() != want[0] || got[0].AskQty.Decimal.String() != want[1] {
				t.Fatalf("published %+v, want one ticker with sizes %v", got, want)
			}
		}
		r.bookSized(btc, 1000, 100, 10.599, 101, 0.983, time.Now())
		sizes("10.599", "0.983")
		r.price(btc, 100.5, 1)
		sizes("10.599", "0.983")
		r.bookSized(btc, 1001, 100, 2, 101, 0.983, time.Now())
		sizes("2", "0.983")
	})
}
