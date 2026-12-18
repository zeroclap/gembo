package positionmanager

// The monitor's subscription against a real Redis (issue #251): what go-redis
// does with a subscription that starts with no channel, and with the ones added
// and dropped later. It skips where there is no Redis, as the store's do.

import (
	"context"
	"errors"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// The venues are named for this test: Pub/Sub is shared by every database of a
// Redis, and a test of another package that runs at the same time hears the
// channels of the venues it shares.
const (
	redisTestLong  = "spreadmonitortest-long"
	redisTestShort = "spreadmonitortest-short"
)

func TestASpreadQuotePublishedToARealRedisClosesThePosition(t *testing.T) {
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 14})
	t.Cleanup(func() { _ = rc.Close() })
	if err := rc.Ping(context.Background()).Err(); err != nil {
		t.Skipf("skipping: redis unavailable: %v", err)
	}

	ps := &closeSignaller{mockPositionStore: newMockPositionStore(), closing: make(chan domain.CloseReason, 1)}
	p := newSpreadPosition("pos-redis", func(p *domain.Position) {
		p.LongExchangeID, p.ShortExchangeID = redisTestLong, redisTestShort
	})
	ps.positions[p.ID] = p
	tr := newTestTrader(ps)
	tr.redis = rc
	ms := newMockMarketStore()
	ms.setTicker(redisTestLong, spreadSymbol, dec("50000"), dec("50010"))
	ms.setTicker(redisTestShort, spreadSymbol, dec("50500"), dec("50510")) // not met
	sm := newSpreadMonitor(tr, ms)
	tr.spreadMonitor = sm
	sm.interval = time.Hour // no poll: only what Redis delivers

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.run(ctx) }()

	long := rediskey.TickerSymbolPubSub(redisTestLong, spreadSymbol)
	short := rediskey.TickerSymbolPubSub(redisTestShort, spreadSymbol)
	subscribers := func(channel string) int64 {
		counts, err := rc.PubSubNumSub(context.Background(), channel).Result()
		if err != nil {
			t.Fatalf("count the subscribers of %s: %v", channel, err)
		}
		return counts[channel]
	}

	sm.note(p)
	waitFor(t, "both legs' channels have a subscriber", func() bool {
		return subscribers(long) == 1 && subscribers(short) == 1
	})
	// A message that says nothing about the market is only a cause to look.
	rc.Publish(context.Background(), long, "{}")
	time.Sleep(2 * sm.minEval) // the position is evaluated at most once per interval
	select {
	case reason := <-ps.closing:
		t.Fatalf("closed on %s with the target not met", reason)
	default:
	}

	ms.setTicker(redisTestShort, spreadSymbol, dec("50000"), dec("50010"))
	published := time.Now()
	rc.Publish(context.Background(), short, "{}")
	select {
	case reason := <-ps.closing:
		// What the poll left to chance, 0 to 2 s after the quote, is a round trip
		// to Redis and two reads here. The store is a fake, so a real close adds
		// its database write.
		t.Logf("the position was marked closing %v after the quote was published", time.Since(published))
		if reason != domain.CloseReasonTargetReached {
			t.Errorf("reason %s, want target_reached", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the quote published to Redis was never acted on")
	}

	// The position is closing: its channels are dropped.
	waitFor(t, "the legs' channels have no subscriber", func() bool {
		return subscribers(long) == 0 && subscribers(short) == 0
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}
