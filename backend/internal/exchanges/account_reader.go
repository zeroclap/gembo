package exchanges

import (
	"fmt"
	"log/slog"

	"github.com/zeroclap/gembo/internal/domain"
	asterex "github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	hyperliquidex "github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
)

// accountReader hides the adapter it reads with, so that whoever holds one cannot
// turn it into a client that sends orders.
type accountReader struct{ base.AccountReader }

// NewAccountReader builds what reads the account of a key (issue #374): nothing
// it returns can send an order, move money or change a setting. A venue that is
// not covered is a base.Unavailable error.
func NewAccountReader(logger *slog.Logger, key domain.CredentialKey) (base.AccountReader, error) {
	var err error
	switch key.ExchangeID {
	case "aster":
		err = asterex.CheckCredential(key.APIKey, key.APISecret)
	case "hyperliquid":
		err = hyperliquidex.CheckCredential(key.APIKey, key.APISecret)
	case "binance", "bybit", "okx":
	case "whitebit":
		err = base.Unavailable{Reason: "WhiteBIT states neither whose a key is nor what it may do; its wallets are not covered yet"}
	default:
		err = base.Unavailable{Reason: "the wallets of " + key.ExchangeID + " are not covered"}
	}
	if err != nil {
		return nil, fmt.Errorf("%s account reader: %w", key.ExchangeID, err)
	}
	adapter, err := newPrivateAdapter(logger, domain.ExchangeCredential{
		ExchangeID: key.ExchangeID, APIKey: key.APIKey, APISecret: key.APISecret, Passphrase: key.Passphrase,
	})
	if err != nil {
		return nil, fmt.Errorf("%s account reader: %w", key.ExchangeID, err)
	}
	reader, ok := adapter.(base.AccountReader)
	if !ok {
		return nil, fmt.Errorf("%s account reader: the adapter reads no account", key.ExchangeID)
	}
	return accountReader{reader}, nil
}
