package exchanges

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// Whoever holds an account reader cannot make it send anything.
func TestAnAccountReaderIsNoTradingClient(t *testing.T) {
	wallet := domain.CredentialKey{
		APIKey:    "0x1111111111111111111111111111111111111111",
		APISecret: "0x0123456789012345678901234567890123456789012345678901234567890123", Passphrase: "p",
	}
	for _, venue := range []string{"aster", "binance", "bybit", "hyperliquid", "okx"} {
		key := wallet
		key.ExchangeID = venue
		r, err := NewAccountReader(slog.New(slog.DiscardHandler), key)
		if err != nil {
			t.Fatalf("%s: %v", venue, err)
		}
		if _, ok := r.(base.PrivateExchange); ok {
			t.Errorf("%s: the reader is a private client", venue)
		}
		if _, ok := r.(interface{ HasCredentials() bool }); ok {
			t.Errorf("%s: the reader shows its adapter's methods", venue)
		}
	}
	for _, venue := range []string{"whitebit", "gate"} {
		var un base.Unavailable
		if _, err := NewAccountReader(slog.New(slog.DiscardHandler), domain.CredentialKey{ExchangeID: venue}); !errors.As(err, &un) || un.Reason == "" {
			t.Errorf("%s: %v, want not available, with a reason", venue, err)
		}
	}
}
