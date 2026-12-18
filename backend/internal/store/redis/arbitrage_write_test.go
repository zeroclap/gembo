package redis

// What a batch of opportunities does to Redis (issue #250): rows stored and
// removed in one pipeline, each change published on the channel of its pair and on
// no other. They run against a real Redis and skip where there is none.
//
// Pub/Sub is global across databases, and other packages' tests publish on the
// same channels while `go test ./...` runs, so each test names a symbol of its own
// and listens only to that.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// pairMessage is what arrived on the channels of one symbol's pairs.
type pairMessage struct {
	channel, payload string
}

// listenToPairs subscribes to the channels of every pair of a symbol, and waits until
// Redis has confirmed it, so that whatever is published afterwards is heard.
func listenToPairs(t *testing.T, rc *goredis.Client, symbol string) (heard func(want int) []pairMessage) {
	t.Helper()
	ctx := context.Background()
	pubsub := rc.PSubscribe(ctx, rediskey.ArbitragePairPubSub("*", symbol, "*", "*"))
	t.Cleanup(func() { _ = pubsub.Close() })
	if _, err := pubsub.Receive(ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	ch := pubsub.Channel()
	return func(want int) []pairMessage {
		var got []pairMessage
		timeout := time.After(2 * time.Second)
		for len(got) < want {
			select {
			case m := <-ch:
				got = append(got, pairMessage{m.Channel, m.Payload})
			case <-timeout:
				t.Fatalf("heard %d of the %d messages published", len(got), want)
			}
		}
		// Anything more than was published would arrive right behind.
		select {
		case m := <-ch:
			got = append(got, pairMessage{m.Channel, m.Payload})
		case <-time.After(100 * time.Millisecond):
		}
		return got
	}
}

func TestABatchStoresAndRemovesInOneRoundTripAndPublishesOnThePairsChannels(t *testing.T) {
	rc := testRedis(t)
	log := &commandLog{}
	rc.AddHook(log)
	s := New(rc)
	ctx := context.Background()
	const symbol = "BATCHTEST/USDT:USDT"
	heard := listenToPairs(t, rc, symbol)

	gone := fundingRow(symbol, "bybit", "okx")
	stays := spreadRow(symbol, "bybit", "okx")
	if err := s.SetArbitrage(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if err := s.SetArbitrage(ctx, stays); err != nil {
		t.Fatal(err)
	}
	heard(2) // the two stores above

	// One of the strategy's rows is stored again, as a new one of another pair, the
	// pair named the other way round; another pair's row is removed.
	fresh := fundingRow(symbol, "okx", "gate") // gate < okx: its key names them in the other order
	removedAt := time.Now().UTC().Truncate(time.Millisecond)
	log.reset()
	err := s.WriteArbitrage(ctx, store.ArbitrageBatch{
		Set:    []domain.Arbitrage{fresh},
		Remove: []store.ArbitrageRef{{Type: gone.Type, Symbol: symbol, ExchangeA: "okx", ExchangeB: "bybit"}},
		At:     removedAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// The row is stored under its pair's key, with its TTL, and its member is in
	// the set; the removed pair has neither.
	freshKey := rediskey.ArbitragePair("funding", symbol, "gate", "okx")
	if ttl := rc.TTL(ctx, freshKey).Val(); ttl <= 100*time.Second || ttl > 120*time.Second {
		t.Errorf("the funding row's TTL is %s, want about 120 s", ttl)
	}
	if ttl := rc.TTL(ctx, rowKey(stays)).Val(); ttl <= 20*time.Second || ttl > 30*time.Second {
		t.Errorf("the spread row's TTL is %s, want about 30 s", ttl)
	}
	if n := rc.Exists(ctx, rowKey(gone)).Val(); n != 0 {
		t.Error("the removed row is still stored")
	}
	members := rc.SMembers(ctx, rediskey.ArbitragePairs()).Val()
	for _, m := range []string{symbol + "|funding|gate|okx", symbol + "|spread|bybit|okx"} {
		if !slices.Contains(members, m) {
			t.Errorf("the set of pairs lacks %s: %v", m, members)
		}
	}
	if slices.Contains(members, rowMember(gone)) {
		t.Error("the removed pair is still in the set of pairs")
	}
	page, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Symbol: symbol})
	if err != nil {
		t.Fatal(err)
	}
	if got := memberOf(page.Rows); !slices.Equal(got, []string{symbol + "|funding|gate|okx"}) {
		t.Errorf("ListArbitrage reads %v, want the new funding row alone", got)
	}

	// It was one pipeline: the commands went together.
	log.mu.Lock()
	sent := len(log.cmds)
	log.mu.Unlock()
	if want := 3 + 3; sent < want { // SET, SADD, PUBLISH; SREM, DEL, PUBLISH (and the stale cleanup, if any)
		t.Errorf("%d commands sent for the batch, want at least %d", sent, want)
	}

	// Each change was published once, on the channel of its pair, the exchanges in
	// order: the row as stored, and the removal as a removal.
	got := heard(2)
	if len(got) != 2 {
		t.Fatalf("heard %d messages for 2 changes: %v", len(got), got)
	}
	byChannel := map[string]string{}
	for _, m := range got {
		byChannel[m.channel] = m.payload
	}
	var row domain.Arbitrage
	payload := byChannel[rediskey.ArbitragePairPubSub("funding", symbol, "gate", "okx")]
	if err := json.Unmarshal([]byte(payload), &row); err != nil || row.Symbol != symbol || row.Version != fresh.Version || !row.UpdatedAt.Equal(fresh.UpdatedAt) {
		t.Errorf("the write was published as %q (%v), want the row", payload, err)
	}
	var removal domain.ArbitrageRemoval
	payload = byChannel[rediskey.ArbitragePairPubSub("funding", symbol, "bybit", "okx")]
	if err := json.Unmarshal([]byte(payload), &removal); err != nil {
		t.Fatalf("the removal was published as %q: %v", payload, err)
	}
	want := domain.ArbitrageRemoval{Removed: true, Type: domain.ArbitrageTypeFunding, Symbol: symbol, ExchangeA: "bybit", ExchangeB: "okx", RemovedAt: removedAt}
	if removal.Removed != want.Removed || removal.Type != want.Type || removal.Symbol != want.Symbol ||
		removal.ExchangeA != want.ExchangeA || removal.ExchangeB != want.ExchangeB || !removal.RemovedAt.Equal(removedAt) {
		t.Errorf("the removal says %+v, want %+v", removal, want)
	}
}

// There is no channel of every pair: nothing is published where the opportunities
// of other pairs would be heard (issue #250).
func TestNothingIsPublishedOnAChannelOfAllPairs(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	const symbol = "ALLPAIRS/USDT:USDT"
	pubsub := rc.PSubscribe(ctx, "gembo:arbitrage:*")
	t.Cleanup(func() { _ = pubsub.Close() })
	if _, err := pubsub.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	ch := pubsub.Channel()

	if err := s.WriteArbitrage(ctx, store.ArbitrageBatch{
		Set:    []domain.Arbitrage{fundingRow(symbol, "bybit", "okx"), spreadRow(symbol, "bybit", "okx")},
		Remove: []store.ArbitrageRef{{Type: domain.ArbitrageTypeSpread, Symbol: symbol, ExchangeA: "bybit", ExchangeB: "gate"}},
		At:     time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(300 * time.Millisecond)
	seen := 0
	for {
		select {
		case m := <-ch:
			if !strings.Contains(m.Channel, symbol) {
				continue // another package's test, on the same server
			}
			seen++
			if !strings.HasPrefix(m.Channel, "gembo:arbitrage:updates:") || !strings.HasSuffix(m.Channel, ":bybit:okx") && !strings.HasSuffix(m.Channel, ":bybit:gate") {
				t.Errorf("published on %s, which is not a pair's channel", m.Channel)
			}
		case <-deadline:
			if seen != 3 {
				t.Errorf("%d messages for 3 changes", seen)
			}
			return
		}
	}
}

func TestRemovingAPairThatIsNotStoredIsNotAnError(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	const symbol = "NOTSTORED/USDT:USDT"
	heard := listenToPairs(t, rc, symbol)
	if err := s.RemoveArbitrage(context.Background(), domain.ArbitrageTypeFunding, symbol, "okx", "bybit"); err != nil {
		t.Fatal(err)
	}
	// A removal is published all the same: a reader that holds the row learns that
	// it is gone, whatever else removed it first.
	got := heard(1)
	if len(got) != 1 || !strings.HasSuffix(got[0].channel, ":bybit:okx") || !strings.Contains(got[0].payload, `"removed":true`) {
		t.Errorf("heard %v, want the removal on the pair's channel", got)
	}
}

func TestAnEmptyBatchSendsNothing(t *testing.T) {
	rc := testRedis(t)
	log := &commandLog{}
	rc.AddHook(log)
	if err := New(rc).WriteArbitrage(context.Background(), store.ArbitrageBatch{}); err != nil {
		t.Fatal(err)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.cmds) != 0 {
		t.Errorf("an empty batch sent %d commands", len(log.cmds))
	}
}

// What the fakes do with a batch is what Redis does, so that a test that uses one
// reads what the API would (storetest.WriteArbitrage; compare
// TestTheFakeAnswersAQueryAsRedisDoes).
func TestTheFakeAppliesABatchAsRedisDoes(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	fake := &fakeTable{rows: map[string]domain.Arbitrage{}}

	symbols := []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}
	first := store.ArbitrageBatch{At: time.Now()}
	for _, symbol := range symbols {
		first.Set = append(first.Set,
			fundingRow(symbol, "bybit", "okx"), spreadRow(symbol, "okx", "bybit"), // the spread names them the other way round
			fundingRow(symbol, "bybit", "gate"), spreadRow(symbol, "gate", "okx"))
	}
	second := store.ArbitrageBatch{
		At:  time.Now(),
		Set: []domain.Arbitrage{fundingRow("BTC/USDT:USDT", "bybit", "okx")}, // stored again
		Remove: []store.ArbitrageRef{
			{Type: domain.ArbitrageTypeSpread, Symbol: "BTC/USDT:USDT", ExchangeA: "bybit", ExchangeB: "okx"}, // named the other way round than it was stored
			{Type: domain.ArbitrageTypeFunding, Symbol: "ETH/USDT:USDT", ExchangeA: "gate", ExchangeB: "bybit"},
			{Type: domain.ArbitrageTypeFunding, Symbol: "XRP/USDT:USDT", ExchangeA: "gate", ExchangeB: "bybit"}, // never stored
		},
	}
	for _, b := range []store.ArbitrageBatch{first, second} {
		if err := s.WriteArbitrage(ctx, b); err != nil {
			t.Fatal(err)
		}
		if err := storetest.WriteArbitrage(ctx, fake, b); err != nil {
			t.Fatal(err)
		}
		for _, q := range []store.ArbitrageQuery{{Type: domain.ArbitrageTypeFunding}, {Type: domain.ArbitrageTypeSpread}, {Type: domain.ArbitrageTypeFunding, Symbol: "ETH/USDT:USDT"}} {
			want, err := s.ListArbitrage(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			got := storetest.SelectArbitrage(fake.list(), q)
			if !slices.Equal(memberOf(got.Rows), memberOf(want.Rows)) {
				t.Errorf("query %+v: the fake reads %v, Redis reads %v", q, memberOf(got.Rows), memberOf(want.Rows))
			}
		}
	}
}

// fakeTable keeps rows as a fake of store.Store would: by member.
type fakeTable struct{ rows map[string]domain.Arbitrage }

func (f *fakeTable) SetArbitrage(_ context.Context, a domain.Arbitrage) error {
	f.rows[rowMember(a)] = a
	return nil
}

func (f *fakeTable) RemoveArbitrage(_ context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error {
	delete(f.rows, store.ArbitrageMember(arbType, symbol, exchangeA, exchangeB))
	return nil
}

func (f *fakeTable) list() []domain.Arbitrage {
	out := make([]domain.Arbitrage, 0, len(f.rows))
	for _, a := range f.rows {
		out = append(out, a)
	}
	return out
}
