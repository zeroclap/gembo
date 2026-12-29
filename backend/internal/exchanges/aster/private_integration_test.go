//go:build private_integration

package aster_test

import (
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// TestPrivateIntegration makes every private call on the Aster CI test account,
// with a real order (issue #243). See internal/privatelive/README.md.
func TestPrivateIntegration(t *testing.T) {
	privatelive.Test(t, "aster", func(cred domain.ExchangeCredential) privatelive.Adapter {
		c := aster.New(slog.New(slog.DiscardHandler),
			aster.WithAPIKey(cred.APIKey),
			aster.WithSecret(cred.APISecret),
		)
		return privatelive.Adapter{
			Client:         c,
			CCXT:           c.CCXT(),
			FundingHistory: c.FundingHistoryOnce,
			// Aster's 24 h statistics carry no bid or ask.
			BookTicker: true,
		}
	})
}
