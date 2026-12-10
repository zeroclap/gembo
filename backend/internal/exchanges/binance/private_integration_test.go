//go:build private_integration

package binance_test

import (
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/binance"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// TestPrivateIntegration makes every private call on the Binance CI test account,
// with a real order (issue #73). See internal/privatelive/README.md.
func TestPrivateIntegration(t *testing.T) {
	privatelive.Test(t, "binance", func(cred domain.ExchangeCredential) privatelive.Adapter {
		c := binance.New(slog.New(slog.DiscardHandler),
			binance.WithAPIKey(cred.APIKey),
			binance.WithSecret(cred.APISecret),
		)
		return privatelive.Adapter{
			Client:         c,
			CCXT:           c.CCXT(),
			FundingHistory: c.FundingHistoryOnce,
			BookTicker:     true,
			Settings:       c.PositionSettings,
		}
	})
}
