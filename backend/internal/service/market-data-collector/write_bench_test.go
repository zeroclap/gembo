package marketdatacollector

// BenchmarkCollectorWrite is what the collector's ticker path does when a venue
// sends it quotes faster than it can store them (issue #254, task 1 of #240; the
// path keeps the latest update of each symbol and writes in batches since issue
// #248, task 2).
//
//	go test ./internal/service/market-data-collector -run '^$' -bench CollectorWrite -benchtime 1x
//
// A venue sends tickers at a fixed rate for benchSeconds, as a stream that does
// not wait for the collector: the channel the adapter would give it holds the
// whole offer, so that its depth shows whether the collector takes what the venue
// sends, instead of being cut at the 256 an adapter's channel really holds (where
// a full channel would hold up the venue's stream). The collector's own
// subscribeToTickers handles them against a real Redis, with a subscriber on the
// ticker channel as the worker is one.
//
// It skips when nothing answers on localhost:6379. It uses database 11 and
// empties it.
//
// Each rate runs twice: with Redis as close as loopback is (rtt=0), and with
// every request to it taking half a millisecond (rtt=500us), what Redis on
// another host costs (issue #75). Before #248 the collector stored one ticker in
// one request and waited for the answer, so a half millisecond capped it near
// 2,000 a second however fast Redis was. The delay is put on each write to the
// connection, so it is a half millisecond of one core spinning, and a pipeline of
// many commands pays it once.
//
// Metrics:
//
//	offered/s      tickers the venue sent a second
//	handled/s      tickers stored or replaced by a newer one of their symbol, a
//	               second, over the time of the offer: what the collector got
//	               through, which is what offered/s must equal for it to keep up
//	stored/s       of those, the tickers written to Redis
//	chan_max       the most the venue's channel held, read every millisecond of the
//	               offer: the part of the stream the collector had not taken yet
//	backlog_end    what the channel still held when the offer ended
//	backlog_max    the most updates a batch held when it was taken to be written
//	backlog_p95    and the 95th percentile of that (the collector_backlog line)
//	batch_avg      tickers stored for each write to Redis
//	queue_p95_ms   the 95th percentile of the time between an update's arrival
//	               and the write that stores it starting (the collector_queue stage)
//	drain_ms       from the end of the offer until every update was stored or
//	               replaced
//
// A collector that keeps up has handled/s equal to offered/s, a channel that
// holds a few and a drain of nothing. One that does not has handled/s below
// offered/s and a channel that grows with the time of the offer: at 20,000 a
// second it would hold the venue's stream up as soon as the real channel's 256
// are full.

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

// countingStore counts what it has stored and how many writes it took, on top of
// the real store. A ticker counts once its write has returned.
type countingStore struct {
	*redistore.Store
	stored atomic.Int64
	writes atomic.Int64
}

func (s *countingStore) SetTickers(ctx context.Context, ts []domain.Ticker) error {
	err := s.Store.SetTickers(ctx, ts)
	s.stored.Add(int64(len(ts)))
	s.writes.Add(1)
	return err
}

// offerResult is what one offer of tickers came to.
type offerResult struct {
	offered                      int
	storedAtEnd, supersededAtEnd int // by the end of the offer
	stored, superseded           int // once everything was stored or replaced
	writes                       int
	window                       time.Duration
	chanMax, backlogEnd          int
	backlogMax, backlogP95       int
	queueP95                     time.Duration
	drain                        time.Duration
}

// handledAtEnd is what the collector had got through by the end of the offer:
// stored, or replaced by a newer update of the symbol.
func (r offerResult) handledAtEnd() int { return r.storedAtEnd + r.supersededAtEnd }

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

	// superseded is read as it is counted, since each read of the counts starts
	// them over.
	var superseded int
	takeSuperseded := func() {
		for _, m := range c.timings.FlushCounts() {
			if m.Stage == "superseded" {
				superseded += m.Total
			}
		}
	}

	start := time.Now()
	sent, chanMax := 0, 0
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for sent < total {
		<-tick.C
		chanMax = max(chanMax, len(venue.tickers))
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
	takeSuperseded()
	res := offerResult{
		offered:         sent,
		storedAtEnd:     int(st.stored.Load()),
		supersededAtEnd: superseded,
		window:          offerEnded.Sub(start),
		chanMax:         chanMax,
		backlogEnd:      len(venue.tickers),
	}

	for int(st.stored.Load())+superseded < total {
		if time.Since(offerEnded) > 2*time.Minute {
			tb.Fatalf("the collector stored %d and replaced %d of %d tickers in two minutes after the offer", st.stored.Load(), superseded, total)
		}
		time.Sleep(time.Millisecond)
		takeSuperseded()
	}
	res.drain = time.Since(offerEnded)
	cancel()
	wg.Wait()
	res.stored, res.superseded, res.writes = int(st.stored.Load()), superseded, int(st.writes.Load())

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
	var handledPerSecond, storedPerSecond float64
	b.ResetTimer()
	for range b.N {
		r := offerTickers(b, rc, rate, benchSeconds)
		sum.offered += r.offered
		sum.stored += r.stored
		sum.writes += r.writes
		handledPerSecond += float64(r.handledAtEnd()) / r.window.Seconds()
		storedPerSecond += float64(r.storedAtEnd) / r.window.Seconds()
		sum.chanMax = max(sum.chanMax, r.chanMax)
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
	b.ReportMetric(storedPerSecond/float64(b.N), "stored/s")
	b.ReportMetric(float64(sum.chanMax), "chan_max")
	b.ReportMetric(float64(sum.backlogEnd), "backlog_end")
	b.ReportMetric(float64(sum.backlogMax), "backlog_max")
	b.ReportMetric(float64(sum.backlogP95), "backlog_p95")
	b.ReportMetric(float64(sum.stored)/float64(max(sum.writes, 1)), "batch_avg")
	b.ReportMetric(float64(sum.queueP95.Microseconds())/1000, "queue_p95_ms")
	b.ReportMetric(float64(sum.drain.Microseconds())/1000, "drain_ms")
}

// The offer reaches the collector whole and is measured, so that a bench that
// reports a backlog of 0 has not just sent nothing.
func TestAnOfferOfTickersIsStoredOrReplacedWholeAndMeasured(t *testing.T) {
	rc := benchRedis(t, 0)

	r := offerTickers(t, rc, 500, 1)

	if r.offered != 500 || r.handledAtEnd() > r.offered {
		t.Fatalf("offered %d, handled %d by the end of the offer, want 500 and at most as many", r.offered, r.handledAtEnd())
	}
	if r.stored+r.superseded != r.offered {
		t.Fatalf("stored %d and replaced %d, want 500 together once drained", r.stored, r.superseded)
	}
	if r.window < time.Second || r.window > 2*time.Second {
		t.Fatalf("the offer took %s, want about 1s: it was not paced at its rate", r.window)
	}
	if r.stored == 0 || r.writes == 0 || r.stored < r.writes {
		t.Fatalf("stored %d tickers in %d writes: the path under test stored nothing", r.stored, r.writes)
	}
	n, err := rc.SCard(context.Background(), "gembo:bench:tickers").Result()
	if err != nil || n == 0 {
		t.Fatalf("no ticker of the venue is in Redis (%d, %v): the path under test stored nothing", n, err)
	}
}

// With every request to Redis taking longer than the gap between updates, the
// collector still takes everything the venue sends and stores what is newest,
// instead of falling behind in the order the updates came (issue #248).
func TestACollectorOnADistantRedisKeepsUpWithTheStream(t *testing.T) {
	rc := benchRedis(t, 500*time.Microsecond)

	r := offerTickers(t, rc, 10_000, 1)

	if r.stored+r.superseded != r.offered {
		t.Errorf("the collector got through %d of %d updates by the end of the drain", r.stored+r.superseded, r.offered)
	}
	// The stream is taken as it comes. Before #248 such a Redis left four fifths of
	// a one-second offer on the channel; a loaded machine may pause the collector
	// for a moment, so the limit is half.
	if r.chanMax > r.offered/2 {
		t.Errorf("the venue's channel held %d of %d updates: the collector did not take the stream as it came", r.chanMax, r.offered)
	}
	// At most one ticker of each symbol waits, whatever the venue sends.
	if r.backlogMax > benchSymbols {
		t.Errorf("a batch held %d tickers, more than the %d symbols there are", r.backlogMax, benchSymbols)
	}
	// What arrived while a write was in flight went in the next one together: one
	// request for many tickers, where a ticker each paid its own half millisecond.
	if r.writes == 0 || float64(r.stored)/float64(r.writes) < 1.5 {
		t.Errorf("%d tickers in %d writes: the collector did not write in batches", r.stored, r.writes)
	}
	// And nothing queues for long: before, 10,000 a second on such a Redis
	// queued tens of thousands of updates and took more than ten seconds.
	if r.queueP95 > time.Second {
		t.Errorf("queue p95 = %s, want well under a second", r.queueP95)
	}
}
