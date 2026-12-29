//go:build private_integration

package bybit_test

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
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
			Settings: func(ctx context.Context, p base.ExchangePosition) (string, decimal.Decimal, error) {
				mode, leverage, err := c.PositionSettings(ctx, p)
				// A position read states the account's mode too (issue #352).
				if err == nil && p.MarginMode != mode {
					err = fmt.Errorf("the position read states margin mode %q, the account %q", p.MarginMode, mode)
				}
				return mode, leverage, err
			},
			TwoPositions: true,
		}
	})
}
