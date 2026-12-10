//go:build private_integration

package binance

import (
	"context"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// What private_integration_test.go, in package binance_test, reaches of the
// adapter.

// CCXT is the instance that makes the REST calls.
func (c *Client) CCXT() *ccxtpro.Binance { return c.api }

// FundingHistoryOnce is one read of what the FundingHistory stream polls.
func (c *Client) FundingHistoryOnce(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	return c.fetchFundingHistory(ctx)
}
