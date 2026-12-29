//go:build private_integration

package hyperliquid

import (
	"context"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// What private_integration_test.go, in package hyperliquid_test, reaches of the
// adapter.

// CCXT is the instance that makes the REST calls. Its FetchTickers gives
// impact prices as bid and ask, which are never nearer than the book's best: the
// spread rule is held to them, so it can only leave out more.
func (c *Client) CCXT() *ccxtpro.Hyperliquid { return c.api }

// FundingHistoryOnce is one read of what the FundingHistory stream polls.
func (c *Client) FundingHistoryOnce(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	return c.fetchFundingHistory(ctx)
}
