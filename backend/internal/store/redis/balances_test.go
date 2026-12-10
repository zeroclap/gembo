package redis

import (
	"context"
	"slices"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Two accounts on one exchange each keep their own balance of a currency, and a
// later reading replaces only its own (issue #154).
func TestBalancesAreStoredPerCredential(t *testing.T) {
	s := New(testRedis(t))
	ctx := context.Background()

	for _, b := range []struct {
		credentialID string
		total        int64
	}{{"c1", 5}, {"c2", 7}, {"c1", 6}} {
		err := s.SetBalance(ctx, domain.Balance{
			UserID: "u1", CredentialID: b.credentialID, ExchangeID: "bybit", Currency: "USDT",
			Total: decimal.NewFromInt(b.total),
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	balances, err := s.ListBalances(ctx, "u1", "bybit")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range balances {
		got = append(got, b.CredentialID+" "+b.Total.String())
	}
	slices.Sort(got)
	if want := []string{"c1 6", "c2 7"}; !slices.Equal(got, want) {
		t.Errorf("balances = %q, want %q", got, want)
	}
}
