package redis

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// A flush clears market data. A user's balances and the heartbeats of their
// position feeds are not that, and without a heartbeat position-manager holds
// its automatic orders (issue #149).
func TestFlushAllKeepsBalancesAndHeartbeats(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	if err := s.SetBalance(ctx, domain.Balance{UserID: "u1", ExchangeID: "bybit", Currency: "USDT", Total: decimal.NewFromInt(5)}); err != nil {
		t.Fatal(err)
	}
	heartbeat := rediskey.UserPositionFeed("u1", "c1")
	if err := rc.Set(ctx, heartbeat, "beat", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMarket(ctx, domain.Market{ExchangeID: "bybit", Symbol: "BTC/USDT:USDT"}); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.FlushAll(ctx)
	if err != nil {
		t.Fatalf("FlushAll: %v", err)
	}
	if deleted != 2 {
		t.Errorf("FlushAll deleted %d keys, want the market and the set that lists it", deleted)
	}
	balances, err := s.ListBalances(ctx, "u1", "bybit")
	if err != nil || len(balances) != 1 || !balances[0].Total.Equal(decimal.NewFromInt(5)) {
		t.Errorf("balances after the flush = %+v, %v, want the one stored", balances, err)
	}
	if got, err := rc.Get(ctx, heartbeat).Result(); err != nil || got != "beat" {
		t.Errorf("heartbeat after the flush = %q, %v", got, err)
	}
	if m, err := s.GetMarket(ctx, "bybit", "BTC/USDT:USDT"); err != nil || m != nil {
		t.Errorf("market after the flush = %+v, %v, want none", m, err)
	}
}
