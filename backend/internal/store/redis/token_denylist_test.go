package redis

import (
	"context"
	"strconv"
	"strings"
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
	got, err := s.Lookup(context.Background(), "never-seen", "nobody")
	if err != nil || got.Ended || !got.UserCutoff.IsZero() {
		t.Fatalf("Lookup(unknown) = %+v, %v, want the empty status, nil", got, err)
	}
}

func TestARevokedTokenIsRevokedUntilItExpires(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	if err := s.Revoke(ctx, "tok-1", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got, err := s.Lookup(ctx, "tok-1", "u"); err != nil || !got.Ended {
		t.Fatalf("Lookup after Revoke = %+v, %v, want Ended, nil", got, err)
	}
	if got, err := s.Lookup(ctx, "tok-2", "u"); err != nil || got.Ended {
		t.Fatalf("Lookup(another token) = %+v, %v, want not Ended, nil", got, err)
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
	if got, err := s.Lookup(ctx, "just-expired", "u"); err != nil || !got.Ended {
		t.Errorf("Lookup(a token that expired 20s ago) = %+v, %v, want Ended, nil", got, err)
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
	if err := s.RevokeUser(context.Background(), "", time.Now(), time.Hour); err == nil {
		t.Fatal("RevokeUser with no user id: err = nil, want an error")
	}
}

func TestARevokedUserHasACutoffInWholeSecondsThatEndsWithTheTokenLifetime(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	through := time.Now().Add(-3 * time.Second).Add(250 * time.Millisecond)
	if err := s.RevokeUser(ctx, "u1", through, time.Hour); err != nil {
		t.Fatalf("RevokeUser: %v", err)
	}
	got, err := s.Lookup(ctx, "any-token", "u1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if want := time.Unix(through.Unix(), 0); !got.UserCutoff.Equal(want) {
		t.Errorf("cutoff = %v, want %v (whole seconds)", got.UserCutoff, want)
	}
	if got.Ended {
		t.Error("a user's cutoff ended a token by id")
	}
	// Another user's tokens are not touched.
	if other, err := s.Lookup(ctx, "any-token", "u2"); err != nil || !other.UserCutoff.IsZero() {
		t.Errorf("Lookup(another user) = %+v, %v, want no cutoff", other, err)
	}
	ttl, err := rc.TTL(ctx, rediskey.TokensRevokedBefore("u1")).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= time.Hour || ttl > time.Hour+revocationMargin {
		t.Errorf("cutoff TTL = %v, want between 1h and 1h%v", ttl, revocationMargin)
	}

	// Ending everything again moves the cutoff on.
	later := time.Now()
	if err := s.RevokeUser(ctx, "u1", later, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Lookup(ctx, "any-token", "u1"); !got.UserCutoff.Equal(time.Unix(later.Unix(), 0)) {
		t.Errorf("cutoff after a second RevokeUser = %v, want %v", got.UserCutoff, time.Unix(later.Unix(), 0))
	}
}

// One answer carries both facts, so the middleware asks Redis once.
func TestLookupAnswersTheTokenAndItsUserTogether(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	if err := s.Revoke(ctx, "tok", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeUser(ctx, "u1", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := rc.ConfigResetStat(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	got, err := s.Lookup(ctx, "tok", "u1")
	if err != nil || !got.Ended || got.UserCutoff.IsZero() {
		t.Fatalf("Lookup = %+v, %v, want Ended and a cutoff", got, err)
	}
	stats, err := rc.Info(ctx, "commandstats").Result()
	if err != nil {
		t.Fatal(err)
	}
	if n := countCalls(stats, "mget"); n != 1 {
		t.Errorf("Lookup made %d MGET calls, want 1\n%s", n, stats)
	}
	if n := countCalls(stats, "exists") + countCalls(stats, "get"); n != 0 {
		t.Errorf("Lookup also made %d separate reads, want none\n%s", n, stats)
	}
}

func countCalls(stats, command string) int {
	for _, line := range strings.Split(stats, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "cmdstat_"+command+":calls="); ok {
			n, _, _ := strings.Cut(rest, ",")
			c, _ := strconv.Atoi(n)
			return c
		}
	}
	return 0
}

// A cutoff that cannot be read is an error and not "no cutoff": the API refuses
// the token on an error, and would accept it on an empty answer.
func TestACutoffThatIsNotATimeIsAnErrorAndNotNoCutoff(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	for _, bad := range []string{"soon", "", "-5", "0", "1.5e9"} {
		if err := rc.Set(ctx, rediskey.TokensRevokedBefore("u1"), bad, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Lookup(ctx, "tok", "u1"); err == nil {
			t.Errorf("Lookup with the cutoff %q = %+v, nil; want an error", bad, got)
		}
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
	if err := s.RevokeUser(ctx, "everywhere-user", time.Now(), time.Hour); err != nil {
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
	if got, err := s.Lookup(ctx, "logged-out", "everywhere-user"); err != nil || !got.Ended || got.UserCutoff.IsZero() {
		t.Fatalf("Lookup after FlushAll = %+v, %v, want Ended and a cutoff, nil: a flush let a logged-out token back in", got, err)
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

	got, err := s.Lookup(context.Background(), "tok", "u")
	if err == nil {
		t.Fatalf("Lookup with Redis down = %+v, nil; want an error", got)
	}
	if got.Ended || !got.UserCutoff.IsZero() {
		t.Errorf("Lookup with Redis down reported %+v along with its error", got)
	}
	if err := s.Revoke(context.Background(), "tok", time.Now().Add(time.Hour)); err == nil {
		t.Error("Revoke with Redis down: err = nil, want an error: the token would look ended")
	}
	if err := s.RevokeUser(context.Background(), "u", time.Now(), time.Hour); err == nil {
		t.Error("RevokeUser with Redis down: err = nil, want an error: the tokens would look ended")
	}
}
