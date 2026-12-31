package exchanges

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// Whoever holds a mover cannot make it send an order, and with no transfer guard
// it sends no money either.
func TestAnInternalMoverIsNoTradingClient(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	for _, venue := range MoveVenues {
		m, err := NewInternalMover(logger, domain.CredentialKey{ExchangeID: venue, APIKey: "k", APISecret: "s", Passphrase: "p"}, nil)
		if err != nil {
			t.Fatalf("%s: %v", venue, err)
		}
		if _, ok := m.(base.PrivateExchange); ok {
			t.Errorf("%s: the mover is a private client", venue)
		}
		if _, ok := m.(interface{ HasCredentials() bool }); ok {
			t.Errorf("%s: the mover shows its adapter's methods", venue)
		}
		if _, err := m.Move(context.Background(), domain.InternalMove{}); !errors.Is(err, base.ErrNotSent) {
			t.Errorf("%s: a move with no guard = %v, want nothing sent", venue, err)
		}
	}
	for _, venue := range []string{"aster", "hyperliquid", "whitebit", "gate"} {
		if _, err := NewInternalMover(logger, domain.CredentialKey{ExchangeID: venue}, nil); err == nil {
			t.Errorf("%s: there is a mover for a venue Gembo moves no money at", venue)
		}
	}
}
