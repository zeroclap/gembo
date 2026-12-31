package redis

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Readings of accounts are a user's, so a flush of market data leaves them; the
// networks are a venue's and are read again (issue #374).
func TestAccountSnapshotsAndNetworks(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()
	now := time.Now().UTC()
	snap := domain.AccountSnapshot{AccountID: "a1", ExchangeID: "bybit", Wallets: []domain.Wallet{
		{Name: "funding", Amounts: []domain.WalletAmount{{Coin: "USDT", Total: decimal.RequireFromString("1.5")}}, ReadAt: &now},
		{Name: "trading", Amounts: []domain.WalletAmount{}, Problem: "no"},
	}}
	if err := s.SetAccountSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := s.SetVenueNetworks(ctx, domain.VenueNetworks{ExchangeID: "bybit", ReadAt: now, Networks: []domain.CoinNetwork{{Coin: "USDT", Chain: "TRX"}}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.GetVenueNetworks(ctx, []string{"bybit", "okx"}); err != nil || len(n) != 1 || n["bybit"].Networks[0].WithdrawFee.Valid {
		t.Errorf("networks = %+v, %v", n, err)
	}
	if _, err := s.FlushAll(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAccountSnapshots(ctx, []string{"a1", "a2"})
	if err != nil || len(got) != 1 {
		t.Fatalf("snapshots = %+v, %v", got, err)
	}
	w := got["a1"].Wallets
	if w[0].Amounts[0].Total.String() != "1.5" || w[0].Amounts[0].Free.Valid || !w[0].ReadAt.Equal(now) || w[1].ReadAt != nil || w[1].Problem != "no" {
		t.Errorf("wallets = %+v", w)
	}
	if got, err := s.GetAccountSnapshots(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("none asked for = %+v, %v", got, err)
	}
}
