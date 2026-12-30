package accountcheck_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accountcheck"
)

type fake struct {
	uid      string
	wallets  []domain.Wallet
	networks []domain.CoinNetwork
	err      error
	asked    []domain.MovementKind
}

func (f *fake) InspectKey(context.Context) (domain.KeyInfo, error) {
	return domain.KeyInfo{AccountUID: f.uid}, nil
}
func (f *fake) Wallets(context.Context) []domain.Wallet { return f.wallets }
func (f *fake) Networks(context.Context, []string) ([]domain.CoinNetwork, error) {
	return f.networks, nil
}
func (f *fake) Movements(_ context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	if q.AccountUID != f.uid || !q.Since.Before(q.Until) {
		return nil, errors.New("a wrong query")
	}
	f.asked = append(f.asked, q.Kind)
	return nil, f.err
}
func (f *fake) Addresses(context.Context, base.AddressQuery) ([]domain.DepositAddress, error) {
	return nil, nil
}

func failing(venue string, f *fake) []string {
	var out []string
	for _, c := range accountcheck.Checks(venue) {
		if c.Run(context.Background(), f) != nil {
			out = append(out, c.Name)
		}
	}
	return out
}

func TestChecks(t *testing.T) {
	now := time.Now()
	good := &fake{uid: "1", wallets: []domain.Wallet{{Name: "trading", ReadAt: &now}}}
	if got := failing("hyperliquid", good); got != nil {
		t.Errorf("a venue that answers fails %v", got)
	}
	if !slices.Equal(good.asked, domain.MovementKinds) {
		t.Errorf("movements asked for: %v", good.asked)
	}
	// A venue without the networks the table names is told of.
	if got := failing("bybit", good); !slices.Equal(got, []string{"networks"}) {
		t.Errorf("without networks it fails %v", got)
	}
	bad := &fake{wallets: []domain.Wallet{{Name: "trading", Problem: "refused"}}}
	if got := failing("aster", bad); !slices.Equal(got, []string{"key", "wallets", "movements_deposit", "movements_withdrawal", "movements_wallet", "movements_account"}) {
		t.Errorf("a venue that answers nothing fails %v", got)
	}
	if !accountcheck.NotServed(base.Unavailable{Reason: "x"}) || accountcheck.NotServed(errors.New("x")) {
		t.Error("not served is an Unavailable and nothing else")
	}
}
