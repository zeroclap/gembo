package venueaccounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
)

var now = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

func b(v bool) *bool { return &v }

// key is a checked key: what it may do, of trade, wallets, accounts, withdraw.
func key(trade, wallets, accounts, withdraw *bool) *domain.KeyCheck {
	return &domain.KeyCheck{Status: domain.KeyCheckOK, Read: b(true), Trade: trade, MoveWallets: wallets, MoveAccounts: accounts, Withdraw: withdraw}
}

func line(caps []Capability) string {
	var out []string
	for _, c := range caps {
		allows := "?"
		if c.KeyAllows != nil {
			allows = fmt.Sprint(*c.KeyAllows)
		}
		out = append(out, fmt.Sprintf("%s=%v/%s", c.Name, c.Available, allows))
	}
	return strings.Join(out, " ")
}

// The three setups an operator may have (issue #344): what Gembo does, and what
// the keys would allow it.
func TestCapabilitiesOfEachSetup(t *testing.T) {
	sub := domain.VenueAccount{ExchangeID: "bybit", Kind: domain.VenueAccountSub, ParentUID: "1"}
	yes, no := b(true), b(false)
	for name, tc := range map[string]struct {
		account domain.VenueAccount
		keys    Keys
		want    string
	}{
		"a sub-account and its trading key": {
			sub, Keys{Trading: []*domain.KeyCheck{key(yes, yes, no, no)}},
			"see_balances=true/true see_history=true/true trade=true/true move_between_wallets=false/true move_to_master=false/false move_from_master=false/? withdraw=false/false",
		},
		"with a master key that cannot withdraw": {
			sub, Keys{Trading: []*domain.KeyCheck{key(yes, yes, no, no)}, Master: []*domain.KeyCheck{key(no, yes, yes, no)}},
			"see_balances=true/true see_history=true/true trade=true/true move_between_wallets=false/true move_to_master=false/true move_from_master=false/true withdraw=false/false",
		},
		"with a master key that can": {
			sub, Keys{Trading: []*domain.KeyCheck{key(yes, yes, no, no)}, Master: []*domain.KeyCheck{key(no, yes, yes, yes)}},
			"see_balances=true/true see_history=true/true trade=true/true move_between_wallets=false/true move_to_master=false/true move_from_master=false/true withdraw=false/true",
		},
		"a master account with a read key": {
			domain.VenueAccount{ExchangeID: "okx", Kind: domain.VenueAccountMaster}, Keys{Read: []*domain.KeyCheck{key(no, no, no, no)}},
			"see_balances=true/true see_history=true/true trade=false/? move_between_wallets=false/false withdraw=false/false",
		},
		// A transfer key makes moves inside the venue available, and nothing out
		// of it (issue #384).
		"a sub-account and its transfer key": {
			sub, Keys{Transfer: key(no, yes, yes, no)},
			"see_balances=false/? see_history=false/? trade=false/? move_between_wallets=true/? move_to_master=true/? move_from_master=false/? withdraw=false/?",
		},
		"a sub-account and its master's transfer key": {
			sub, Keys{MasterTransfer: key(no, yes, yes, no)},
			"see_balances=false/? see_history=false/? trade=false/? move_between_wallets=false/? move_to_master=true/? move_from_master=true/? withdraw=false/?",
		},
		"binance moves between accounts by the master's key alone": {
			domain.VenueAccount{ExchangeID: "binance", Kind: domain.VenueAccountSub}, Keys{Transfer: key(no, yes, yes, no)},
			"see_balances=false/? see_history=false/? trade=false/? move_between_wallets=true/? move_to_master=false/? move_from_master=false/? withdraw=false/?",
		},
		"a venue Gembo moves nothing at": {
			domain.VenueAccount{ExchangeID: "aster"}, Keys{Transfer: key(no, yes, yes, no)},
			"see_balances=false/? see_history=false/? trade=false/? move_between_wallets=false/? withdraw=false/?",
		},
		"no key at all": {
			domain.VenueAccount{ExchangeID: "okx", Kind: domain.VenueAccountMaster}, Keys{},
			"see_balances=false/? see_history=false/? trade=false/? move_between_wallets=false/? withdraw=false/?",
		},
		"a key that was never checked": {
			domain.VenueAccount{ExchangeID: "okx"}, Keys{Trading: []*domain.KeyCheck{nil}},
			"see_balances=false/? see_history=false/? trade=false/? move_between_wallets=false/? withdraw=false/?",
		},
		// What one key does not state is not a no because another says so.
		"a permission that is not stated": {
			domain.VenueAccount{ExchangeID: "okx"}, Keys{Trading: []*domain.KeyCheck{key(yes, nil, nil, no), key(yes, no, no, no)}},
			"see_balances=true/true see_history=true/true trade=true/true move_between_wallets=false/? withdraw=false/false",
		},
	} {
		caps := Capabilities(tc.account, tc.keys)
		if got := line(caps); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
		for _, c := range caps {
			if !c.Available && c.Reason == "" {
				t.Errorf("%s: %s is not available and does not say why", name, c.Name)
			}
			if c.Name == Withdraw && c.Available {
				t.Errorf("%s: a withdrawal is said to be available, and Gembo sends none", name)
			}
		}
	}
}

// The venues said to be moved at are those Gembo has a mover of.
func TestMoversAreTheVenuesMovedAt(t *testing.T) {
	if !slices.Equal(Movers, exchanges.MoveVenues) {
		t.Errorf("Movers is %v and Gembo moves money at %v", Movers, exchanges.MoveVenues)
	}
}

func TestReadOnlyRefusesAnyOtherKey(t *testing.T) {
	read := domain.KeyInfo{Read: b(true), Trade: b(false), MoveWallets: b(false), MoveAccounts: b(false), Withdraw: b(false)}
	if err := ReadOnly(read); err != nil {
		t.Errorf("a read-only key: %v", err)
	}
	for name, change := range map[string]func(*domain.KeyInfo){
		"trades": func(k *domain.KeyInfo) { k.Trade = b(true) }, "withdraws": func(k *domain.KeyInfo) { k.Withdraw = b(true) },
		"moves": func(k *domain.KeyInfo) { k.MoveWallets = b(true) }, "sends": func(k *domain.KeyInfo) { k.MoveAccounts = b(true) },
		"does not say": func(k *domain.KeyInfo) { k.Withdraw = nil }, "cannot read": func(k *domain.KeyInfo) { k.Read = nil },
	} {
		k := read
		change(&k)
		var not ErrNotReadOnly
		if err := ReadOnly(k); !errors.As(err, &not) {
			t.Errorf("a key that %s was taken: %v", name, err)
		}
	}
}

func TestWarningsOfATradingKey(t *testing.T) {
	soon, past := now.Add(48*time.Hour), now.Add(-time.Hour)
	for name, tc := range map[string]struct {
		info domain.KeyInfo
		want []string
	}{
		"nothing to say": {domain.KeyInfo{Trade: b(true), Withdraw: b(false), IPRestricted: b(true)}, nil},
		"not stated":     {domain.KeyInfo{}, nil},
		"withdraws":      {domain.KeyInfo{Withdraw: b(true)}, []string{"can withdraw"}},
		"cannot trade":   {domain.KeyInfo{Trade: b(false)}, []string{"cannot trade"}},
		"any address":    {domain.KeyInfo{IPRestricted: b(false)}, []string{"any address"}},
		"expires":        {domain.KeyInfo{ExpiresAt: &soon}, []string{"expires on 2027-01-01"}},
		"expired":        {domain.KeyInfo{ExpiresAt: &past}, []string{"has expired"}},
	} {
		got := TradingWarnings(CheckOf(tc.info, nil, now), now)
		if len(got) != len(tc.want) {
			t.Errorf("%s: %q", name, got)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], tc.want[i]) {
				t.Errorf("%s: %q, want %q in it", name, got[i], tc.want[i])
			}
		}
	}
}

type memory struct {
	store.VenueAccountStore
	account  domain.VenueAccount
	linked   string
	check    domain.KeyCheck
	recorded int
}

func (m *memory) SaveVenueAccount(_ context.Context, a domain.VenueAccount) (*domain.VenueAccount, error) {
	a.ID = "account-" + a.VenueUID
	m.account = a
	return &a, nil
}

func (m *memory) SetCredentialCheck(_ context.Context, _ domain.ExchangeCredential, accountID string, check domain.KeyCheck) (bool, error) {
	m.linked, m.check = accountID, check
	m.recorded++
	return true, nil
}

func TestCheckingACredential(t *testing.T) {
	cred := domain.ExchangeCredential{ID: "c", UserID: "u", ExchangeID: "bybit", APIKey: "k"}
	m := &memory{}
	info := domain.KeyInfo{AccountUID: "77", Kind: domain.VenueAccountSub, ParentUID: "70", Read: b(true), Trade: b(true)}
	c := Checker{Store: m, Now: func() time.Time { return now }, Inspect: func(_ context.Context, k domain.CredentialKey) (domain.KeyInfo, error) {
		if k.ExchangeID != "bybit" || k.APIKey != "k" {
			t.Errorf("asked about %s", k.ExchangeID)
		}
		return info, nil
	}}
	if _, _, err := c.Credential(context.Background(), cred); err != nil {
		t.Fatal(err)
	}
	if m.linked != "account-77" || m.check.Status != domain.KeyCheckOK || m.account.KindSource != domain.FactFromVenue || m.account.ParentUID != "70" {
		t.Errorf("linked %q to %+v with %+v", m.linked, m.account, m.check)
	}
	cred.VenueAccountID = "account-1"
	check, _, _ := c.Credential(context.Background(), cred)
	if len(check.Warnings) != 1 || !strings.Contains(check.Warnings[0], "another account") {
		t.Errorf("warnings = %q, want that the account changed", check.Warnings)
	}

	// A failed check links nothing and says nothing the venue wrote.
	c.Inspect = func(context.Context, domain.CredentialKey) (domain.KeyInfo, error) {
		return domain.KeyInfo{}, &ccxt.Error{Type: "AuthenticationError", Message: "key k of uid 77 is invalid"}
	}
	check, cause, err := c.Credential(context.Background(), cred)
	if err != nil || cause == nil || check.Status != domain.KeyCheckFailed || m.linked != "" || strings.Contains(check.Reason, "77") {
		t.Errorf("failed check = %+v, linked %q, %v", check, m.linked, err)
	}
	c.Inspect = func(context.Context, domain.CredentialKey) (domain.KeyInfo, error) {
		return domain.KeyInfo{}, base.Unavailable{Reason: "not served"}
	}
	if check, _, _ = c.Credential(context.Background(), cred); check.Status != domain.KeyCheckNotStated || check.Reason != "not served" {
		t.Errorf("check = %+v, want not stated", check)
	}

	// A process that is stopping records nothing against the key.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.recorded = 0
	c.Inspect = func(ctx context.Context, _ domain.CredentialKey) (domain.KeyInfo, error) {
		return domain.KeyInfo{}, ctx.Err()
	}
	if _, _, err := c.Credential(ctx, cred); err == nil || m.recorded != 0 {
		t.Errorf("a cancelled check was recorded: %v", err)
	}
}
