package marketdatacollector

// BenchmarkCollectorWrite is what the collector's ticker path does when a venue
// sends it quotes faster than it can store them (issue #254, task 1 of #240).
//
//	go test ./internal/service/market-data-collector -run '^$' -bench CollectorWrite -benchtime 1x
//
// A venue sends tickers at a fixed rate for benchSeconds, as a stream that does
// not wait for the collector: the channel the adapter would give it holds the
// whole offer, so that the backlog shows how far behind the collector falls
// instead of being cut at the 256 an adapter's channel really holds (where a
// full channel would hold up the venue's stream). The collector's own
// subscribeToTickers handles them against a real Redis, with a subscriber on the
// ticker channel as the worker is one.
//
// It skips when nothing answers on localhost:6379. It uses database 11 and
// empties it.
//
// Each rate runs twice: with Redis as close as loopback is (rtt=0), and with
// every request to it taking half a millisecond (rtt=500us), what Redis on
// another host costs (issue #75). The collector stores one ticker in one request
// and waits for the answer, so a half millisecond caps it near 2,000 a second
// however fast Redis is. The delay is put on each write to the connection, so
// it is a half millisecond of one core spinning, and a pipeline of many commands
// pays it once.
//
// Metrics:
//
//	offered/s      tickers the venue sent a second
//	handled/s      tickers stored a second, over the time of the offer
//	backlog_max    the most that waited on the channel when one was taken off it
//	backlog_p95    and the 95th percentile of that
//	backlog_end    what still waited when the offer ended
//	queue_p95_ms   the 95th percentile of the time between an update's arrival
//	               and the collector taking it (the collector_queue stage)
//	drain_ms       from the end of the offer until every ticker was stored
//
// A collector that keeps up has a backlog of a few and a drain of nothing. One
// that does not has handled/s below offered/s and a backlog that grows with the
// time of the offer: at 20,000 a second it would hold the venue's stream up as
// soon as the real channel's 256 are full.

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/hook"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

const (
	benchSeconds = 3
	benchSymbols = 500
)

// slowConn waits before each write, which is the time to reach Redis and back for
// a client that sends a request and waits for its answer.
type slowConn struct {
	net.Conn
	rtt time.Duration
}

func (c slowConn) Write(b []byte) (int, error) {
	// A sleep this short lasts several milliseconds on some hosts (a container on
	// a Mac sleeps about 3 ms for 500 us), so the wait is a spin.
	for start := time.Now(); time.Since(start) < c.rtt; {
		runtime.Gosched()
	}
	return c.Conn.Write(b)
}

// benchRedis is a client of the local Redis whose every request takes rtt more.
func benchRedis(tb testing.TB, rtt time.Duration) *goredis.Client {
	tb.Helper()
	rc := goredis.NewClient(&goredis.Options{
		Addr: "localhost:6379", DB: 11,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil || rtt == 0 {
				return conn, err
			}
			return slowConn{Conn: conn, rtt: rtt}, nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		tb.Skipf("skipping: redis unavailable: %v", err)
	}
	if err := rc.FlushDB(ctx).Err(); err != nil {
		tb.Fatalf("clear the bench database: %v", err)
	}
	tb.Cleanup(func() {
		_ = rc.FlushDB(context.Background()).Err()
		_ = rc.Close()
	})
	return rc
}

// countingStore counts the tickers it has stored, on top of the real store.
type countingStore struct {
	*redistore.Store
	stored atomic.Int64
}

func (s *countingStore) SetTicker(ctx context.Context, t domain.Ticker) error {
	err := s.Store.SetTicker(ctx, t)
	s.stored.Add(1)
	return err
}

// offerResult is what one offer of tickers came to.
type offerResult struct {
	offered, handled       int
	window                 time.Duration
	backlogMax, backlogP95 int
	backlogEnd             int
	queueP95               time.Duration
	drain                  time.Duration
}

// offerTickers sends tickers of benchSymbols symbols at perSecond for seconds
// through a collector that stores them in Redis, and waits for it to finish
// what it was given.
func offerTickers(tb testing.TB, rc *goredis.Client, perSecond, seconds int) offerResult {
	tb.Helper()
	total := perSecond * seconds
	venue := &streamVenue{id: "bench", tickers: make(chan domain.Ticker, total+1)}
	st := &countingStore{Store: redistore.New(rc)}
	c := New(nil, st, rc, hook.NoopEmitter{}, slog.New(slog.DiscardHandler), domain.MarketFilter{}, WithLatencyLog(time.Hour))

	symbols := make([]string, benchSymbols)
	for i := range symbols {
		symbols[i] = fmt.Sprintf("C%03d/USDT:USDT", i)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// What the worker does with the channel: it takes every message.
	sub := rc.PSubscribe(ctx, "gembo:*:ticker:updates")
	defer func() { _ = sub.Close() }()
	if _, err := sub.Receive(ctx); err != nil {
		tb.Fatalf("subscribe: %v", err)
	}
	go func() {
		for range sub.Channel() {
		}
	}()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := c.subscribeToTickers(ctx, venue, symbols); err != nil && ctx.Err() == nil {
			tb.Errorf("collector: %v", err)
		}
	}()

	start := time.Now()
	sent := 0
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for sent < total {
		<-tick.C
		due := min(int(time.Since(start).Seconds()*float64(perSecond)), total)
		for ; sent < due; sent++ {
			now := time.Now()
			bid := 100 + float64(sent%97)*0.01
			venue.tickers <- domain.Ticker{
				ExchangeID: "bench", Symbol: symbols[sent%len(symbols)],
				Price: decimal.NewFromFloat(bid), Bid: decimal.NewFromFloat(bid), Ask: decimal.NewFromFloat(bid + 0.01),
				UpdatedAt:  now,
				SourceTime: now.Add(-50 * time.Millisecond), ReceivedAt: now, QuoteReceivedAt: now,
			}
		}
	}
	offerEnded := time.Now()
	res := offerResult{
		offered:    sent,
		handled:    int(st.stored.Load()),
		window:     offerEnded.Sub(start),
		backlogEnd: len(venue.tickers),
	}

	for st.stored.Load() < int64(total) {
		if time.Since(offerEnded) > 2*time.Minute {
			tb.Fatalf("the collector stored %d of %d tickers in two minutes after the offer", st.stored.Load(), total)
		}
		time.Sleep(time.Millisecond)
	}
	res.drain = time.Since(offerEnded)
	cancel()
	wg.Wait()

	for _, l := range c.timings.FlushLevels() {
		if l.Stage == "collector_backlog" {
			res.backlogMax, res.backlogP95 = l.Max, l.P95
		}
	}
	for _, d := range c.timings.Flush() {
		if d.Stage == "collector_queue" {
			res.queueP95 = d.P95
		}
	}
	return res
}

func BenchmarkCollectorWrite(b *testing.B) {
	for _, rate := range []int{2_000, 10_000, 20_000} {
		for _, rtt := range []time.Duration{0, 500 * time.Microsecond} {
			b.Run(fmt.Sprintf("rate=%dk/rtt=%s", rate/1000, rttName(rtt)), func(b *testing.B) {
				benchCollectorWrite(b, rate, rtt)
			})
		}
	}
}

func rttName(rtt time.Duration) string {
	if rtt == 0 {
		return "0"
	}
	return fmt.Sprintf("%dus", rtt.Microseconds())
}

func benchCollectorWrite(b *testing.B, rate int, rtt time.Duration) {
	rc := benchRedis(b, rtt)
	var sum offerResult
	var handledPerSecond float64
	b.ResetTimer()
	for range b.N {
		r := offerTickers(b, rc, rate, benchSeconds)
		sum.offered += r.offered
		handledPerSecond += float64(r.handled) / r.window.Seconds()
		sum.backlogMax = max(sum.backlogMax, r.backlogMax)
		sum.backlogP95 = max(sum.backlogP95, r.backlogP95)
		sum.backlogEnd = max(sum.backlogEnd, r.backlogEnd)
		sum.queueP95 = max(sum.queueP95, r.queueP95)
		sum.drain = max(sum.drain, r.drain)
		sum.window += r.window
	}
	b.StopTimer()
	b.ReportMetric(float64(sum.offered)/sum.window.Seconds(), "offered/s")
	b.ReportMetric(handledPerSecond/float64(b.N), "handled/s")
	b.ReportMetric(float64(sum.backlogMax), "backlog_max")
	b.ReportMetric(float64(sum.backlogP95), "backlog_p95")
	b.ReportMetric(float64(sum.backlogEnd), "backlog_end")
	b.ReportMetric(float64(sum.queueP95.Microseconds())/1000, "queue_p95_ms")
	b.ReportMetric(float64(sum.drain.Microseconds())/1000, "drain_ms")
}

// The offer reaches the collector whole and is measured, so that a bench that
// reports a backlog of 0 has not just sent nothing.
func TestAnOfferOfTickersIsStoredWholeAndMeasured(t *testing.T) {
	rc := benchRedis(t, 0)

	r := offerTickers(t, rc, 500, 1)

	if r.offered != 500 || r.handled > r.offered {
		t.Fatalf("offered %d, handled %d by the end of the offer, want 500 and at most as many", r.offered, r.handled)
	}
	if r.window < time.Second || r.window > 2*time.Second {
		t.Fatalf("the offer took %s, want about 1s: it was not paced at its rate", r.window)
	}
	n, err := rc.SCard(context.Background(), "gembo:bench:tickers").Result()
	if err != nil || n == 0 {
		t.Fatalf("no ticker of the venue is in Redis (%d, %v): the path under test stored nothing", n, err)
	}
}
