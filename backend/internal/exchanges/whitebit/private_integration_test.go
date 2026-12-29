//go:build private_integration

package whitebit_test

import (
	"log/slog"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/whitebit"
	"github.com/zeroclap/gembo/internal/privatelive"
)

// publicData is the CCXT instance the market is picked with. Asked for every
// ticker, it reads the venue's statistics of every market, which state no bid or
// ask; asked for the perpetuals', it reads the futures list, which does.
type publicData struct{ *ccxtpro.Whitebit }

func (p publicData) FetchTickers(options ...ccxt.FetchTickersOptions) (ccxt.Tickers, error) {
	return p.Whitebit.FetchTickers(append(options, ccxt.WithFetchTickersParams(map[string]any{"type": "swap"}))...)
}

// TestPrivateIntegration makes every private call on the WhiteBIT CI test
// account, with a real order (issue #337). See internal/privatelive/README.md.
func TestPrivateIntegration(t *testing.T) {
	privatelive.Test(t, "whitebit", func(cred domain.ExchangeCredential) privatelive.Adapter {
		c := whitebit.New(slog.New(slog.DiscardHandler),
			whitebit.WithAPIKey(cred.APIKey),
			whitebit.WithSecret(cred.APISecret),
		)
		return privatelive.Adapter{
			Client:            c,
			CCXT:              publicData{c.CCXT()},
			Signed:            c.Signed(),
			FundingHistory:    c.FundingHistoryOnce,
			MarginMode:        "cross",
			AbsenceUnprovable: true,
		}
	})
}
