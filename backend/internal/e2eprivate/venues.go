package e2eprivate

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// account is what the run uses of a test account's private adapter.
type account interface {
	accountflat.Venue
	FetchBalance(ctx context.Context) ([]base.Balance, error)
}

// Opener builds the adapter of one test account.
type Opener func(domain.ExchangeCredential) (account, error)

// OpenAccount builds an adapter behind a close-only order guard, so that what it
// sends can only reduce: the e2e's own reads and closes at the venues, which are
// not Gembo's, cannot open exposure whatever bug they have.
func OpenAccount(cred domain.ExchangeCredential) (account, error) {
	a, err := exchanges.NewPrivateExchangeFromCredential(
		slog.New(slog.DiscardHandler), cred, orderguard.NewCloseOnly(config.EnvCI))
	if err != nil {
		return nil, err
	}
	return a, nil
}

// AccountVenues reads and closes at the test accounts, each with its own key and
// no help from Gembo's records. It is the part of the run that cannot be fooled by
// a bug in what is under test.
type AccountVenues struct {
	accounts map[string]account
	creds    map[string]domain.ExchangeCredential
	settle   accountflat.Options
}

// NewAccountVenues reads each venue's key from getenv and opens its account. It
// fails, naming the venue and never a key, when one is missing or cannot be
// opened.
func NewAccountVenues(venues []string, getenv func(string) string, open Opener) (*AccountVenues, error) {
	av := &AccountVenues{accounts: map[string]account{}, creds: map[string]domain.ExchangeCredential{}}
	for _, id := range venues {
		cred, complete := ciaccounts.Credential(id, getenv)
		if !complete {
			return nil, fmt.Errorf("the %s test account's key is not complete in the environment", id)
		}
		a, err := open(cred)
		if err != nil {
			return nil, fmt.Errorf("open the %s test account: %w", id, err)
		}
		av.accounts[id], av.creds[id] = a, cred
	}
	return av, nil
}

// Credentials returns the keys of the accounts, for storing them in the stack
// under test. They are not printed anywhere.
func (v *AccountVenues) Credentials() []domain.ExchangeCredential {
	var out []domain.ExchangeCredential
	for _, id := range ciaccounts.Venues {
		if c, ok := v.creds[id]; ok {
			out = append(out, c)
		}
	}
	return out
}

func (v *AccountVenues) account(venue string) (account, error) {
	a, ok := v.accounts[venue]
	if !ok {
		return nil, fmt.Errorf("no test account for %s", venue)
	}
	return a, nil
}

// SettleCoin is the coin a venue's account holds its margin in.
func SettleCoin(venue string) string {
	if coin, own := domain.VenueSettleAsset(venue); own {
		return coin
	}
	return "USDT"
}

// FreeUSD is the free balance of the venue's derivatives wallet, in the coin its
// contracts settle in, which counts as dollars.
func (v *AccountVenues) FreeUSD(ctx context.Context, venue string) (decimal.Decimal, error) {
	a, err := v.account(venue)
	if err != nil {
		return decimal.Zero, err
	}
	balances, err := a.FetchBalance(ctx)
	if err != nil {
		return decimal.Zero, err
	}
	for _, b := range balances {
		if b.Currency == SettleCoin(venue) {
			return b.Free, nil
		}
	}
	return decimal.Zero, fmt.Errorf("the account has no %s balance listed", SettleCoin(venue))
}

// Open lists everything the account holds.
func (v *AccountVenues) Open(ctx context.Context, venue string) ([]base.ExchangePosition, error) {
	a, err := v.account(venue)
	if err != nil {
		return nil, err
	}
	return accountflat.Open(ctx, a)
}

// CloseAt closes what the account holds in one market, past Gembo.
func (v *AccountVenues) CloseAt(ctx context.Context, venue, symbol string) error {
	a, err := v.account(venue)
	if err != nil {
		return err
	}
	return accountflat.CloseSymbol(ctx, a, symbol)
}

// Flatten closes everything the account holds and reads it again.
func (v *AccountVenues) Flatten(ctx context.Context, venue string) accountflat.Result {
	a, err := v.account(venue)
	if err != nil {
		return accountflat.Result{Venue: venue, ReadErr: err}
	}
	return accountflat.Flatten(ctx, a, v.settle)
}
