package accountcheck_test

import (
	"context"
	"errors"
	"slices"
	"strings"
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

// What is printed of a failure says why, and nothing of the account.
func TestReason(t *testing.T) {
	reason := func(venue, name string, f *fake) string {
		for _, c := range accountcheck.Checks(venue) {
			if c.Name == name {
				return accountcheck.Reason(c.Run(context.Background(), f))
			}
		}
		t.Fatalf("no check %s", name)
		return ""
	}
	f := &fake{uid: "1", wallets: []domain.Wallet{{Name: "funding", Problem: "refused"}, {Name: "trading", Problem: "late"}},
		networks: []domain.CoinNetwork{{Coin: "USDT", Chain: "USDT-New", Contract: "0xnew"}},
		err:      errors.New(`okx {"code":"50120","msg":"account 12345 may not"}`)}
	if got := reason("okx", "wallets", f); got != "the funding wallet: refused; the trading wallet: late" {
		t.Errorf("wallets: %s", got)
	}
	if got := reason("okx", "networks", f); !strings.Contains(got, "USDT-TRC20") || !strings.Contains(got, "USDT-New (0xnew)") || !strings.Contains(got, "USDC is not found on") {
		t.Errorf("networks: %s", got)
	}
	if got := reason("okx", "movements_wallet", f); got != "the venue refused the request (its code 50120)" {
		t.Errorf("movements: %s", got)
	}
}
