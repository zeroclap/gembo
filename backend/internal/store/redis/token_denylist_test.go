package redis

import (
	"context"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/pkg/rediskey"
)

// testRedis is a Redis for one test, or a skip when there is none on this
// machine, as the API's WebSocket tests do. It uses database 14 and removes
// every key it made, so that it shares nothing with those tests on database 15.
func testRedis(t *testing.T) *goredis.Client {
	t.Helper()
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 14})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		t.Skipf("skipping: redis unavailable: %v", err)
	}
	if err := rc.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("clear the test database: %v", err)
	}
	t.Cleanup(func() {
		_ = rc.FlushDB(context.Background()).Err()
		_ = rc.Close()
	})
	return rc
}

func TestAnUnknownTokenIsNotRevoked(t *testing.T) {
	s := New(testRedis(t))
	got, err := s.Revoked(context.Background(), "never-seen")
	if err != nil || got {
		t.Fatalf("Revoked(unknown) = %v, %v, want false, nil", got, err)
	}
}

func TestARevokedTokenIsRevokedUntilItExpires(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	if err := s.Revoke(ctx, "tok-1", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got, err := s.Revoked(ctx, "tok-1"); err != nil || !got {
		t.Fatalf("Revoked after Revoke = %v, %v, want true, nil", got, err)
	}
	if got, err := s.Revoked(ctx, "tok-2"); err != nil || got {
		t.Fatalf("Revoked(another token) = %v, %v, want false, nil", got, err)
	}

	// The entry lives as long as the token could be used, and a margin: Redis
	// drops it by itself, so the list never needs sweeping.
	ttl, err := rc.TTL(ctx, rediskey.RevokedToken("tok-1")).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= time.Hour || ttl > time.Hour+revocationMargin {
		t.Errorf("entry TTL = %v, want between 1h and 1h%v", ttl, revocationMargin)
	}

	// Ending a token that is already ended is not an error.
	if err := s.Revoke(ctx, "tok-1", time.Now().Add(time.Hour)); err != nil {
		t.Errorf("second Revoke: %v", err)
	}
}

func TestAnEntryOutlivesTheTokenByTheMarginAndNoLonger(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	// Expired 20 s ago: a clock that differs a little must not let it out.
	if err := s.Revoke(ctx, "just-expired", time.Now().Add(-20*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Revoked(ctx, "just-expired"); err != nil || !got {
		t.Errorf("Revoked(a token that expired 20s ago) = %v, %v, want true, nil", got, err)
	}
	ttl, _ := rc.TTL(ctx, rediskey.RevokedToken("just-expired")).Result()
	if ttl <= 0 || ttl > revocationMargin-15*time.Second {
		t.Errorf("TTL = %v, want what is left of the margin", ttl)
	}

	// Expired beyond the margin: nothing to remember, and nothing is written.
	if err := s.Revoke(ctx, "long-expired", time.Now().Add(-2*revocationMargin)); err != nil {
		t.Fatal(err)
	}
	if n, _ := rc.Exists(ctx, rediskey.RevokedToken("long-expired")).Result(); n != 0 {
		t.Error("an entry was written for a token that expired long ago")
	}
}

func TestRevokeNeedsATokenID(t *testing.T) {
	s := New(testRedis(t))
	if err := s.Revoke(context.Background(), "", time.Now().Add(time.Hour)); err == nil {
		t.Fatal("Revoke with no token id: err = nil, want an error")
	}
}

// A flush clears market data. It must not let a logged-out token back in.
func TestFlushAllKeepsTheRevokedTokens(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	if err := s.Revoke(ctx, "logged-out", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{rediskey.Ticker("bybit", "BTC/USDT:USDT"), rediskey.Tickers("bybit"), rediskey.Balance("okx", "USDT")} {
		if err := rc.Set(ctx, key, "x", 0).Err(); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := s.FlushAll(ctx)
	if err != nil {
		t.Fatalf("FlushAll: %v", err)
	}
	if deleted != 3 {
		t.Errorf("FlushAll deleted %d keys, want the 3 market keys", deleted)
	}
	if got, err := s.Revoked(ctx, "logged-out"); err != nil || !got {
		t.Fatalf("Revoked after FlushAll = %v, %v, want true, nil: a flush let a logged-out token back in", got, err)
	}
	if n, _ := rc.Exists(ctx, rediskey.Ticker("bybit", "BTC/USDT:USDT")).Result(); n != 0 {
		t.Error("FlushAll left a market key behind")
	}
}

// An answer that could not be read is an error, never "not revoked": the API
// refuses the token on an error, and would accept it on a false.
func TestAnUnreachableRedisIsAnErrorAndNotAnAnswer(t *testing.T) {
	rc := goredis.NewClient(&goredis.Options{
		Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond, MaxRetries: -1,
	})
	t.Cleanup(func() { _ = rc.Close() })
	s := New(rc)

	got, err := s.Revoked(context.Background(), "tok")
	if err == nil {
		t.Fatalf("Revoked with Redis down = %v, nil; want an error", got)
	}
	if got {
		t.Error("Revoked with Redis down reported true along with its error")
	}
	if err := s.Revoke(context.Background(), "tok", time.Now().Add(time.Hour)); err == nil {
		t.Error("Revoke with Redis down: err = nil, want an error: the token would look ended")
	}
}
