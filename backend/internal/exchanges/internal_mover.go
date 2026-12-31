package exchanges

import (
	"fmt"
	"log/slog"
	"slices"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
)

// MoveVenues are the venues Gembo moves money within (issue #384).
var MoveVenues = []string{"binance", "bybit", "okx"}

// NewInternalMover builds what moves a coin between wallets and accounts of one
// venue with a transfer key (issue #384), behind the transfer guard: nothing it
// returns can send an order, withdraw or change a setting. With a nil guard it
// sends nothing and can still look a move up.
func NewInternalMover(logger *slog.Logger, key domain.CredentialKey, guard *transferguard.Guard) (base.InternalMover, error) {
	if !slices.Contains(MoveVenues, key.ExchangeID) {
		return nil, fmt.Errorf("no money is moved at %s", key.ExchangeID)
	}
	adapter, err := newPrivateAdapter(logger, domain.ExchangeCredential{
		ExchangeID: key.ExchangeID, APIKey: key.APIKey, APISecret: key.APISecret, Passphrase: key.Passphrase,
	})
	if err != nil {
		return nil, fmt.Errorf("%s mover: %w", key.ExchangeID, err)
	}
	mover, ok := adapter.(base.InternalMover)
	if !ok {
		return nil, fmt.Errorf("%s mover: the adapter moves no money", key.ExchangeID)
	}
	return transferguard.Wrap(mover, guard), nil
}
