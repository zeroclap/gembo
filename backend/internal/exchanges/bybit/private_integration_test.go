//go:build private_integration

package bybit_test

import (
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/bybit"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// TestPrivateIntegration makes every private call on the Bybit CI test account,
// with real orders (issue #73). See internal/privatelive/README.md.
func TestPrivateIntegration(t *testing.T) {
	privatelive.Test(t, "bybit", func(cred domain.ExchangeCredential) privatelive.Adapter {
		c := bybit.New(slog.New(slog.DiscardHandler),
			bybit.WithAPIKey(cred.APIKey),
			bybit.WithSecret(cred.APISecret),
		)
		return privatelive.Adapter{
			Client:         c,
			CCXT:           c.CCXT(),
			FundingHistory: c.FundingHistoryOnce,
			Settings:       c.PositionSettings,
			TwoPositions:   true,
		}
	})
}
