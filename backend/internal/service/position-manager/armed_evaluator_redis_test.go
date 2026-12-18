package positionmanager

// The evaluator's subscription against a real Redis (issue #252): what go-redis
// does with a subscription that starts with no channel, and with the pair
// channels added and dropped later, and what arbitrage-worker publishes on them.
// It skips where there is no Redis, as the store's do.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestAnOfferPublishedToARealRedisHandsTheDealOverAndARemovalDoesNot(t *testing.T) {
	ctx := context.Background()
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 14})
	t.Cleanup(func() { _ = rc.Close() })
	if err := rc.Ping(ctx).Err(); err != nil {
		t.Skipf("skipping: redis unavailable: %v", err)
	}

	a := newArmedTrader()
	a.tr.redis = rc
	if err := a.tr.marketStore.SetArbitrage(ctx, fundingOffer("5")); err != nil { // below the 10 % the deal waits for
		t.Fatal(err)
	}
	e := newArmedEvaluator(a.tr) // its own subscription, to the real Redis
	ticks := make(chan time.Time)
	e.ticks = ticks

	// Pub/Sub is shared by every database of a Redis and every test that runs
	// against it: count what is there before, and what this evaluator adds.
	subscribers := func() int64 {
		counts, err := rc.PubSubNumSub(ctx, btcFunding).Result()
		if err != nil {
			t.Fatalf("count the subscribers of %s: %v", btcFunding, err)
		}
		return counts[btcFunding]
	}
	others := subscribers()

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- e.run(runCtx) }()

	ticks <- time.Now()
	waitFor(t, "the deal's pair channel has a subscriber", func() bool { return subscribers() == others+1 })

	// What arbitrage-worker publishes when its pair stops qualifying.
	removal, err := json.Marshal(domain.ArbitrageRemoval{
		Removed: true, Type: domain.ArbitrageTypeFunding, Symbol: limitsSymbol,
		ExchangeA: "bybit", ExchangeB: "okx", RemovedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rc.Publish(ctx, btcFunding, removal)
	time.Sleep(3 * e.minEval)
	select {
	case d := <-a.tr.armed.ready:
		t.Fatalf("deal %s handed over on a removal", d.ID)
	default:
	}
	if a.deal.State != domain.DealStateArmed {
		t.Fatalf("deal %s: a removal does not end it", a.deal.State)
	}

	// The pair qualifies, with an offer that meets the bounds, and the worker
	// publishes the row it wrote.
	offer := fundingOffer("20")
	if err := a.tr.marketStore.SetArbitrage(ctx, offer); err != nil {
		t.Fatal(err)
	}
	written, err := json.Marshal(offer)
	if err != nil {
		t.Fatal(err)
	}
	published := time.Now()
	rc.Publish(ctx, btcFunding, written)

	select {
	case d := <-a.tr.armed.ready:
		// What the tick left to chance, 0 to 2 s after the write, is a round trip
		// to Redis and one read here. The stores are fakes, so a real entry adds the
		// database's reads and both books.
		t.Logf("the deal was handed over %v after the offer was published", time.Since(published))
		if d.ID != a.deal.ID {
			t.Errorf("handed over %s, want %s", d.ID, a.deal.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the offer published to Redis was never acted on")
	}

	// It is with the executor: its channel is left.
	waitFor(t, "the handed deal's channel is dropped", func() bool { return subscribers() == others })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}
