package positionmanager

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

func TestNewTradingExchangeFromCredential_Binance(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cred := domain.ExchangeCredential{
		ID:         "cred-binance",
		ExchangeID: "binance",
		APIKey:     "key",
		APISecret:  "secret",
	}

	exch, err := exchanges.NewPrivateExchangeFromCredential(logger, cred, nil)
	if err != nil {
		t.Fatalf("NewPrivateExchangeFromCredential() error = %v", err)
	}
	if exch.ID() != "binance" {
		t.Fatalf("exchange ID = %q, want %q", exch.ID(), "binance")
	}
	if !exch.HasCredentials() {
		t.Fatal("expected Binance exchange to report configured credentials")
	}
}

// oneCredential is a user store with the long leg's credential, or none, and
// that can fail to be read.
type oneCredential struct {
	*mockUserStore
	stored *domain.ExchangeCredential
	err    error
}

func (s *oneCredential) GetExchangeCredentialByID(context.Context, string, string) (*domain.ExchangeCredential, error) {
	if s.err != nil || s.stored == nil {
		return nil, s.err
	}
	c := *s.stored
	return &c, nil
}

// keyedClient is a client that remembers the secret it was built with.
type keyedClient struct {
	base.PrivateExchange
	secret string
}

// A client follows the stored key without a restart: a changed key is used from
// the next call, and a removed one not at all (issue #148).
func TestLegClientFollowsTheStoredCredential(t *testing.T) {
	for name, clientFor := range map[string]func(*Trader, context.Context, *domain.Position, string) (base.PrivateExchange, error){
		"the client that trades": (*Trader).tradingExchangeForLeg,
		"the client that reads":  (*Trader).readingExchangeForLeg,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			us := &oneCredential{mockUserStore: newMockUserStore(), stored: &domain.ExchangeCredential{
				ID: "cred-long", UserID: "test-user-id", ExchangeID: "bybit", Title: "main", APIKey: "key", APISecret: "first",
			}}
			// No exchange is registered, so the client is built from the credential.
			tr := newTestTrader(newMockPositionStore())
			tr.userStore = us
			tr.readers = make(map[string]cachedClient)
			built := 0
			tr.newClient = func(_ *slog.Logger, c domain.ExchangeCredential, _ *orderguard.Guard) (base.PrivateExchange, error) {
				built++
				return &keyedClient{secret: c.APISecret}, nil
			}
			p := newOpenPosition()
			use := func(wantSecret string, wantBuilt int) {
				t.Helper()
				ex, err := clientFor(tr, ctx, p, "long")
				if err != nil {
					t.Fatal(err)
				}
				if got := ex.(*keyedClient).secret; got != wantSecret || built != wantBuilt {
					t.Errorf("client signs with %q after %d built, want %q after %d", got, built, wantSecret, wantBuilt)
				}
			}

			use("first", 1)
			use("first", 1)
			us.stored.Title, us.stored.IsDefault = "renamed", true
			use("first", 1) // the key is the same, so is the client

			us.stored.APISecret = "second"
			use("second", 2)
			use("second", 2)

			// A read that fails gives no client: the key may be gone.
			us.err = errors.New("database is away")
			if ex, err := clientFor(tr, ctx, p, "long"); err == nil {
				t.Errorf("client %v while the credential cannot be read", ex)
			}
			us.err = nil
			use("second", 2)

			us.stored = nil
			if ex, err := clientFor(tr, ctx, p, "long"); err == nil {
				t.Errorf("client %v for a removed credential", ex)
			}
			if n := len(tr.clients) + len(tr.readers); n != 0 {
				t.Errorf("%d clients of a removed credential are kept", n)
			}
		})
	}
}
