package arbitrageworker

// The worker against a real Redis: the subscription, the snapshot and a
// connection that is cut. They skip when nothing answers on localhost:6379 and use
// database 12, which they empty. Redis Pub/Sub is global across databases, so
// these tests run their own venues and the worker ignores every other.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

var clientSeq atomic.Int64

// workerRedis is a client that names its connections, so that a test can cut the
// worker's subscription and nothing else.
func workerRedis(t *testing.T) (*goredis.Client, string) {
	t.Helper()
	name := fmt.Sprintf("worker-test-%d-%d", time.Now().UnixNano(), clientSeq.Add(1))
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 12, ClientName: name})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		t.Skipf("skipping: redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return rc, name
}

// cutSubscription closes the pub/sub connection that the client named name holds,
// as a network failure would.
func cutSubscription(t *testing.T, rc *goredis.Client, name string) {
	t.Helper()
	ctx := context.Background()
	list, err := rc.Do(ctx, "CLIENT", "LIST", "TYPE", "pubsub").Text()
	if err != nil {
		t.Fatal(err)
	}
	cut := 0
	for line := range strings.SplitSeq(list, "\n") {
		if !strings.Contains(line, " name="+name+" ") {
			continue
		}
		for field := range strings.FieldsSeq(line) {
			if id, ok := strings.CutPrefix(field, "id="); ok {
				if _, err := strconv.Atoi(id); err != nil {
					t.Fatalf("client id %q is not a number", id)
				}
				if err := rc.Do(ctx, "CLIENT", "KILL", "ID", id).Err(); err != nil {
					t.Fatal(err)
				}
				cut++
			}
		}
	}
	if cut == 0 {
		t.Fatalf("no subscription of %s to cut in:\n%s", name, list)
	}
}

type redisWorld struct {
	rc     *goredis.Client
	st     *redistore.Store
	venues []string
	symbol string
	t0     time.Time
}

// newRedisWorld stores a market of two venues and one symbol, as the collectors
// would have.
func newRedisWorld(t *testing.T) *redisWorld {
	t.Helper()
	rc, _ := workerRedis(t)
	ctx := context.Background()
	if err := rc.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.FlushDB(context.Background()).Err() })

	w := &redisWorld{rc: rc, st: redistore.New(rc), venues: []string{"wkra", "wkrb"}, symbol: "BTC/USDT:USDT", t0: time.Now()}
	for v, venue := range w.venues {
		must(t, w.st.SetMarket(ctx, market(venue, w.symbol)))
		must(t, w.st.SetTicker(ctx, ticker(venue, w.symbol, fmt.Sprintf("%d.00", 100+v), fmt.Sprintf("%d.10", 100+v), time.Now())))
		must(t, w.st.SetFundingRate(ctx, funding(venue, w.symbol, fmt.Sprintf("0.000%d", 1+v), time.Now(), time.Now().Add(time.Hour))))
	}
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// start runs a worker on the world with the client rc, and stops it with the test.
func (w *redisWorld) start(t *testing.T, rc *goredis.Client, opts ...Option) *Worker {
	t.Helper()
	log := quiet
	wk := New(rc, w.st,
		arbitrage.NewCalculator(w.st, log), arbitrage.NewSpreadCalculator(w.st, log),
		w.venues, log, append([]Option{WithMinSymbolInterval(0)}, opts...)...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- wk.Run(ctx) }()
	t.Cleanup(func() { stopped(t, cancel, done) })
	return wk
}

// spreadBid is the bid of the quote of venue that the stored spread opportunity
// of the world's pair carries, or false if there is none.
func (w *redisWorld) spreadBid(t *testing.T, venue string) (decimal.Decimal, bool) {
	t.Helper()
	a, err := w.st.GetArbitrage(context.Background(), domain.ArbitrageTypeSpread, w.symbol, w.venues[0], w.venues[1])
	if err != nil {
		t.Fatal(err)
	}
	if a == nil || a.Spread == nil {
		return decimal.Zero, false
	}
	if a.Spread.BuyExchangeID == venue {
		return a.Spread.BuyBid, true
	}
	return a.Spread.SellBid, true
}

func TestRunBuildsOpportunitiesFromTheStoreAndFollowsItsMessages(t *testing.T) {
	w := newRedisWorld(t)
	rc, _ := workerRedis(t)
	w.start(t, rc)

	waitFor(t, "the opportunities of the snapshot", func() bool {
		_, ok := w.spreadBid(t, w.venues[0])
		return ok
	})
	if got, _ := w.spreadBid(t, w.venues[0]); got.String() != "100" {
		t.Fatalf("wkra's bid in the first opportunity is %s, want 100", got)
	}

	// A quote that changes reaches the stored opportunity at once: no timer sits
	// between the message and the recompute.
	for i, bid := range []string{"100.50", "100.70", "100.20"} {
		start := time.Now()
		must(t, w.st.SetTicker(context.Background(), ticker(w.venues[0], w.symbol, bid, "101.10", time.Now())))
		want := decimal.RequireFromString(bid)
		deadline := time.Now().Add(2 * time.Second)
		for {
			if got, _ := w.spreadBid(t, w.venues[0]); got.Equal(want) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("change %d: the opportunity does not carry the new bid %s after 2 s", i, bid)
			}
			time.Sleep(time.Millisecond)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Errorf("change %d took %s to reach the stored opportunity, want under 500 ms", i, took)
		}
	}
}

func TestRunReloadsAfterTheSubscriptionIsCut(t *testing.T) {
	w := newRedisWorld(t)
	rc, name := workerRedis(t)
	w.start(t, rc)
	waitFor(t, "the opportunities of the snapshot", func() bool {
		_, ok := w.spreadBid(t, w.venues[0])
		return ok
	})

	// While the connection is down a collector stores a new quote, and the message
	// that announces it reaches nobody. Here the quote is stored with no message at
	// all, which is what that is.
	cutSubscription(t, rc, name)
	data, err := json.Marshal(ticker(w.venues[0], w.symbol, "105.00", "105.10", time.Now()))
	must(t, err)
	must(t, rc.Set(context.Background(), rediskey.Ticker(w.venues[0], w.symbol), data, time.Minute).Err())

	waitFor(t, "the quote that no message carried", func() bool {
		got, _ := w.spreadBid(t, w.venues[0])
		return got.Equal(decimal.RequireFromString("105"))
	})

	// The worker is on its new connection: a message is followed again.
	must(t, w.st.SetTicker(context.Background(), ticker(w.venues[0], w.symbol, "106.00", "106.10", time.Now())))
	waitFor(t, "a message on the new connection", func() bool {
		got, _ := w.spreadBid(t, w.venues[0])
		return got.Equal(decimal.RequireFromString("106"))
	})
}

// A worker that starts before the collector has stored the markets finds them
// when the first quotes come in, not a minute later (issue #249): this is how the
// e2e starts them, a few milliseconds apart.
func TestRunFindsTheMarketsOfACollectorThatStartedAfterIt(t *testing.T) {
	w := newRedisWorld(t)
	ctx := context.Background()
	// The world has its markets; take them away until the worker is running.
	for _, venue := range w.venues {
		must(t, w.rc.Del(ctx, rediskey.Market(venue, w.symbol)).Err())
		must(t, w.rc.SRem(ctx, rediskey.Markets(venue), w.symbol).Err())
	}
	rc, _ := workerRedis(t)
	w.start(t, rc)
	time.Sleep(200 * time.Millisecond)
	if _, ok := w.spreadBid(t, w.venues[0]); ok {
		t.Fatal("an opportunity was made with no market of its contracts")
	}

	for v, venue := range w.venues {
		must(t, w.st.SetMarket(ctx, market(venue, w.symbol)))
		must(t, w.st.SetTicker(ctx, ticker(venue, w.symbol, fmt.Sprintf("%d.00", 100+v), fmt.Sprintf("%d.10", 100+v), time.Now())))
	}
	waitFor(t, "the opportunity once the markets are stored and a quote comes in", func() bool {
		_, ok := w.spreadBid(t, w.venues[0])
		return ok
	})
}

// A pair that stops qualifying is removed from Redis by the worker, and announced
// on its pair's channel, without waiting for the row to expire (issue #250): here
// a venue that stops quoting, with quotes that are good for 600 ms.
func TestRunRemovesAPairWhoseQuoteWentStaleAndAnnouncesIt(t *testing.T) {
	w := newRedisWorld(t)
	ctx := context.Background()
	policy := domain.DefaultQualityPolicy()
	policy.MaxTickerAge = 600 * time.Millisecond

	// What the API would hear: the pair's channels, subscribed before the worker.
	listener, _ := workerRedis(t)
	pubsub := listener.Subscribe(ctx,
		rediskey.ArbitragePairPubSub("spread", w.symbol, w.venues[0], w.venues[1]),
		rediskey.ArbitragePairPubSub("funding", w.symbol, w.venues[0], w.venues[1]))
	t.Cleanup(func() { _ = pubsub.Close() })
	for range 2 {
		if _, err := pubsub.Receive(ctx); err != nil {
			t.Fatal(err)
		}
	}
	heard := pubsub.Channel()

	// The quotes were stored a moment ago, so the pair is there at first, and gone
	// once they have aged.
	log := quiet
	rc, _ := workerRedis(t)
	wk := New(rc, w.st,
		arbitrage.NewCalculator(w.st, log, arbitrage.WithQualityPolicy(policy)),
		arbitrage.NewSpreadCalculator(w.st, log, arbitrage.WithQualityPolicy(policy)),
		w.venues, log, WithMinSymbolInterval(0))
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- wk.Run(runCtx) }()
	t.Cleanup(func() { stopped(t, cancel, done) })

	stored := func() (spread, funding bool) {
		s, err := w.st.GetArbitrage(ctx, domain.ArbitrageTypeSpread, w.symbol, w.venues[0], w.venues[1])
		must(t, err)
		f, err := w.st.GetArbitrage(ctx, domain.ArbitrageTypeFunding, w.symbol, w.venues[0], w.venues[1])
		must(t, err)
		return s != nil, f != nil
	}
	waitFor(t, "the pair's opportunities", func() bool { s, f := stored(); return s && f })

	// Nothing refreshes the quotes: the sweep finds them aged and the worker removes
	// both rows, well before their TTLs (30 s and 120 s).
	waitFor(t, "the opportunities of the pair to be removed", func() bool { s, f := stored(); return !s && !f })
	members, err := w.rc.SMembers(ctx, rediskey.ArbitragePairs()).Result()
	must(t, err)
	if len(members) != 0 {
		t.Errorf("the set of pairs still holds %v", members)
	}

	removed := map[string]bool{}
	deadline := time.After(2 * time.Second)
	for len(removed) < 2 {
		select {
		case m := <-heard:
			var gone domain.ArbitrageRemoval
			if json.Unmarshal([]byte(m.Payload), &gone) == nil && gone.Removed {
				if gone.Symbol != w.symbol || gone.RemovedAt.IsZero() {
					t.Errorf("a removal says %+v", gone)
				}
				removed[string(gone.Type)] = true
			}
		case <-deadline:
			t.Fatalf("heard the removal of %v, want both the funding and the spread opportunity", removed)
		}
	}
}
