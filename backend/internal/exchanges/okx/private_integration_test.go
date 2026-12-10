//go:build private_integration

package okx_test

import (
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/okx"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// TestPrivateIntegration makes every private call on the OKX CI test account,
// with a real order (issue #73). See internal/privatelive/README.md.
func TestPrivateIntegration(t *testing.T) {
	privatelive.Test(t, "okx", func(cred domain.ExchangeCredential) privatelive.Adapter {
		c := okx.New(slog.New(slog.DiscardHandler),
			okx.WithAPIKey(cred.APIKey),
			okx.WithSecret(cred.APISecret),
			okx.WithPassphrase(cred.Passphrase),
		)
		return privatelive.Adapter{
			Client:         c,
			CCXT:           c.CCXT(),
			FundingHistory: c.FundingHistoryOnce,
		}
	})
}
