package okx

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPageMax is the most rows OKX returns in one page of funding history.
const historyPageMax = 400

var _ base.FundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader. The rate of a settlement
// is OKX's realizedRate, what was paid. OKX keeps about 94 days.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("okx fetch funding history %s: %w", symbol, err)
	}
	rows, err := c.historyRows(ctx, symbol, w)
	if err != nil {
		return nil, fmt.Errorf("okx fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("okx fetch funding history %s: %w", symbol, err)
	}
	return settlements, nil
}

// historyRows reads symbol's rows of w, newest first.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, err
	}
	return ccxtutil.ReadNewestFirst(ctx, w, c.historyPage, func(untilMs int64) ([]ccxt.FundingRateHistory, error) {
		// Given only a start, which is what CCXT sends for one, OKX answers
		// with the oldest rows after it. With "after", which CCXT does not
		// set, it answers with the newest before it.
		return c.api.FetchFundingRateHistory(
			ccxt.WithFetchFundingRateHistorySymbol(symbol),
			ccxt.WithFetchFundingRateHistorySince(w.SinceMs),
			ccxt.WithFetchFundingRateHistoryLimit(int64(c.historyPage)),
			ccxt.WithFetchFundingRateHistoryParams(map[string]any{"after": untilMs + 1}),
		)
	})
}
