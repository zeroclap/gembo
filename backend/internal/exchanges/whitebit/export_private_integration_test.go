//go:build private_integration

package whitebit

import (
	"context"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// What private_integration_test.go, in package whitebit_test, reaches of the
// adapter.

// CCXT is the instance the public data is read with.
func (c *Client) CCXT() *ccxtpro.Whitebit { return c.api }

// Signed is what sends the signed requests, which CCXT makes none of.
func (c *Client) Signed() any { return c.private }

// FundingHistoryOnce is one read of what the FundingHistory stream polls.
func (c *Client) FundingHistoryOnce(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	return c.fetchFundingHistory(ctx)
}
