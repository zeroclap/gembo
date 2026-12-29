//go:build private_integration

package hyperliquid_test

import (
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// TestPrivateIntegration makes every private call on the Hyperliquid CI test account,
// with a real order (issue #246). See internal/privatelive/README.md.
func TestPrivateIntegration(t *testing.T) {
	privatelive.Test(t, "hyperliquid", func(cred domain.ExchangeCredential) privatelive.Adapter {
		c := hyperliquid.New(slog.New(slog.DiscardHandler),
			hyperliquid.WithAPIKey(cred.APIKey),
			hyperliquid.WithSecret(cred.APISecret),
		)
		return privatelive.Adapter{
			Client:         c,
			CCXT:           c.CCXT(),
			FundingHistory: c.FundingHistoryOnce,
		}
	})
}
