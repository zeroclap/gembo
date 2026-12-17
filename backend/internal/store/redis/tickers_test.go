package redis

// SetTickers and SetFundingRates store many in one pipeline (issue #248). They
// run against a real Redis and skip where there is none, as the others do.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// tickersTestVenue is the venue these tests store for. Pub/Sub is shared by every
// database of a Redis, so tests of other packages that run at the same time hear
// and make messages on the channels of any venue they share: a test of a channel
// uses a venue of its own, and reads only its messages.
const tickersTestVenue = "tickerstest"

func tickerOf(symbol, bid string) domain.Ticker {
	now := time.Now().UTC().Truncate(time.Millisecond)
	return domain.Ticker{
		ExchangeID: tickersTestVenue, Symbol: symbol,
		Price: decimal.RequireFromString(bid), Bid: decimal.RequireFromString(bid), Ask: decimal.RequireFromString(bid).Add(decimal.RequireFromString("0.5")),
		UpdatedAt: now, SourceTime: now, ReceivedAt: now, QuoteReceivedAt: now,
	}
}

// listener is a subscription whose messages a test reads.
type listener struct {
	sub *goredis.PubSub
}

// listen subscribes to channels (or patterns) and returns once the subscription
// is confirmed, so that nothing published afterwards is missed.
func listen(t *testing.T, rc *goredis.Client, pattern bool, channels ...string) *listener {
	t.Helper()
	ctx := context.Background()
	var sub *goredis.PubSub
	if pattern {
		sub = rc.PSubscribe(ctx, channels...)
	} else {
		sub = rc.Subscribe(ctx, channels...)
	}
	t.Cleanup(func() { _ = sub.Close() })
	for range channels {
		if _, err := sub.Receive(ctx); err != nil {
			t.Fatalf("subscribe: %v", err)
		}
	}
	return &listener{sub: sub}
}

// got returns the messages received within wait, as channel and payload.
func (l *listener) got(wait time.Duration) (out []goredis.Message) {
	deadline := time.After(wait)
	for {
		select {
		case m := <-l.sub.Channel():
			out = append(out, *m)
		case <-deadline:
			return out
		}
	}
}

func TestSetTickersStoresEachTickerAsOneCallEachWould(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	batch := []domain.Ticker{tickerOf("BTC/USDT:USDT", "61000"), tickerOf("ETH/USDT:USDT", "3000"), tickerOf("SOL/USDT:USDT", "150")}
	all := listen(t, rc, false, rediskey.TickerPubSub(tickersTestVenue))
	eth := listen(t, rc, false, rediskey.TickerSymbolPubSub(tickersTestVenue, "ETH/USDT:USDT"))

	if err := s.SetTickers(ctx, batch); err != nil {
		t.Fatal(err)
	}

	// Each ticker is under its key, with a TTL, and its symbol is in the set.
	for _, want := range batch {
		got, err := s.GetTicker(ctx, tickersTestVenue, want.Symbol)
		if err != nil || got == nil || !got.Bid.Equal(want.Bid) {
			t.Fatalf("ticker %s = %+v, %v; want bid %s", want.Symbol, got, err, want.Bid)
		}
		ttl, err := rc.TTL(ctx, rediskey.Ticker(tickersTestVenue, want.Symbol)).Result()
		if err != nil || ttl <= 0 || ttl > tickerTTL {
			t.Errorf("ticker %s ttl = %s, %v; want within (0, %s]", want.Symbol, ttl, err, tickerTTL)
		}
	}
	members, err := rc.SMembers(ctx, rediskey.Tickers(tickersTestVenue)).Result()
	slices.Sort(members)
	if err != nil || !slices.Equal(members, []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "SOL/USDT:USDT"}) {
		t.Errorf("tickers set = %v, %v", members, err)
	}

	// The venue's channel gets every ticker in order, with the stored payload.
	msgs := all.got(300 * time.Millisecond)
	if len(msgs) != 3 {
		t.Fatalf("venue channel got %d messages, want 3", len(msgs))
	}
	for i, m := range msgs {
		stored, err := rc.Get(ctx, rediskey.Ticker(tickersTestVenue, batch[i].Symbol)).Result()
		if err != nil || m.Payload != stored {
			t.Errorf("message %d = %s, want what was stored (%s, %v)", i, m.Payload, stored, err)
		}
	}
	// A symbol's channel gets that symbol's ticker and no other.
	msgs = eth.got(300 * time.Millisecond)
	if len(msgs) != 1 || msgs[0].Channel != "gembo:"+tickersTestVenue+":ticker:updates:ETH/USDT:USDT" {
		t.Fatalf("ETH channel got %+v, want its one ticker", msgs)
	}
	var onWire domain.Ticker
	if err := json.Unmarshal([]byte(msgs[0].Payload), &onWire); err != nil || onWire.Symbol != "ETH/USDT:USDT" {
		t.Errorf("payload = %s, %v", msgs[0].Payload, err)
	}
}

// The worker's pattern is the venue channel's name with a venue in it. A ticker's
// own channel must not match it, or the worker would be told of each ticker twice.
func TestTheWorkersPatternDoesNotHearASymbolsChannel(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	worker := listen(t, rc, true, "gembo:*:ticker:updates", "gembo:*:funding:updates")

	if err := s.SetTickers(context.Background(), []domain.Ticker{tickerOf("BTC/USDT:USDT", "61000"), tickerOf("ETH/USDT:USDT", "3000")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFundingRates(context.Background(), []domain.FundingRate{rateOf("BTC/USDT:USDT", "0.0001")}); err != nil {
		t.Fatal(err)
	}

	// The patterns hear every venue's channels, including those of tests of other
	// packages running now: only this test's venue is read.
	var channels []string
	for _, m := range worker.got(300 * time.Millisecond) {
		if strings.HasPrefix(m.Channel, "gembo:"+tickersTestVenue+":") {
			channels = append(channels, m.Channel)
		}
	}
	want := []string{
		"gembo:" + tickersTestVenue + ":ticker:updates",
		"gembo:" + tickersTestVenue + ":ticker:updates",
		"gembo:" + tickersTestVenue + ":funding:updates",
	}
	if !slices.Equal(channels, want) {
		t.Fatalf("the worker's patterns heard %v, want %v", channels, want)
	}
}

func TestSetTickerIsASetTickersOfOne(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	sym := listen(t, rc, false, rediskey.TickerSymbolPubSub(tickersTestVenue, "BTC/USDT:USDT"))

	if err := s.SetTicker(context.Background(), tickerOf("BTC/USDT:USDT", "61000")); err != nil {
		t.Fatal(err)
	}

	if msgs := sym.got(300 * time.Millisecond); len(msgs) != 1 {
		t.Fatalf("symbol channel got %d messages, want 1", len(msgs))
	}
	if n, _ := rc.Exists(context.Background(), rediskey.Ticker(tickersTestVenue, "BTC/USDT:USDT")).Result(); n != 1 {
		t.Error("the ticker is not stored")
	}
}

func TestAnEmptyBatchStoresNothing(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	if err := s.SetTickers(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFundingRates(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := rc.DBSize(context.Background()).Result(); n != 0 {
		t.Errorf("%d keys after two empty batches", n)
	}
}

// One ticker that cannot be encoded does not take its batch with it.
func TestATickerThatCannotBeEncodedIsNamedAndTheRestAreStored(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	bad := tickerOf("BAD/USDT:USDT", "1")
	bad.SourceTime = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) // JSON has no such year

	err := s.SetTickers(context.Background(), []domain.Ticker{tickerOf("BTC/USDT:USDT", "61000"), bad, tickerOf("ETH/USDT:USDT", "3000")})

	if err == nil || !strings.Contains(err.Error(), "BAD/USDT:USDT") {
		t.Fatalf("error = %v, want it to name the ticker that failed", err)
	}
	for _, sym := range []string{"BTC/USDT:USDT", "ETH/USDT:USDT"} {
		if got, _ := s.GetTicker(context.Background(), tickersTestVenue, sym); got == nil {
			t.Errorf("%s was not stored with the batch", sym)
		}
	}
	if got, _ := s.GetTicker(context.Background(), tickersTestVenue, "BAD/USDT:USDT"); got != nil {
		t.Error("the ticker that cannot be encoded was stored")
	}
}

func TestACanceledContextFailsTheBatch(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.SetTickers(ctx, []domain.Ticker{tickerOf("BTC/USDT:USDT", "61000")}); err == nil {
		t.Fatal("a batch sent on a canceled context reports no error")
	}
}

func rateOf(symbol, rate string) domain.FundingRate {
	now := time.Now().UTC().Truncate(time.Millisecond)
	return domain.FundingRate{
		ExchangeID: tickersTestVenue, Symbol: symbol, Rate: decimal.RequireFromString(rate),
		NextFundingTime: now.Add(time.Hour), IntervalHours: 8, UpdatedAt: now, FetchedAt: now,
	}
}

func TestSetFundingRatesStoresEachRateAsOneCallEachWould(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	all := listen(t, rc, false, rediskey.FundingRatePubSub(tickersTestVenue))

	if err := s.SetFundingRates(ctx, []domain.FundingRate{rateOf("BTC/USDT:USDT", "0.0001"), rateOf("ETH/USDT:USDT", "-0.0002")}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetFundingRate(ctx, tickersTestVenue, "ETH/USDT:USDT")
	if err != nil || got == nil || got.Rate.String() != "-0.0002" {
		t.Fatalf("rate = %+v, %v", got, err)
	}
	// A funding rate has no expiry, as before.
	if ttl, _ := rc.TTL(ctx, rediskey.FundingRate(tickersTestVenue, "ETH/USDT:USDT")).Result(); ttl != -1 {
		t.Errorf("ttl = %s, want none", ttl)
	}
	members, _ := rc.SMembers(ctx, rediskey.FundingRates(tickersTestVenue)).Result()
	slices.Sort(members)
	if !slices.Equal(members, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}) {
		t.Errorf("funding set = %v", members)
	}
	if msgs := all.got(300 * time.Millisecond); len(msgs) != 2 {
		t.Errorf("funding channel got %d messages, want 2", len(msgs))
	}
}
