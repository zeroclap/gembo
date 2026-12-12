package bybit

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPageMax is the most rows Bybit returns in one page of funding history.
const historyPageMax = 200

var _ base.FundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch funding history %s: %w", symbol, err)
	}
	rows, err := c.historyRows(ctx, symbol, w)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("bybit fetch funding history %s: %w", symbol, err)
	}
	return settlements, nil
}

// historyRows reads symbol's rows of w. Bybit answers newest first.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, err
	}
	return ccxtutil.ReadNewestFirst(ctx, w, c.historyPage, func(untilMs int64) ([]ccxt.FundingRateHistory, error) {
		// Both ends are given: without an end CCXT works one out from the
		// funding interval in its market cache, which goes stale.
		return c.api.FetchFundingRateHistory(
			ccxt.WithFetchFundingRateHistorySymbol(symbol),
			ccxt.WithFetchFundingRateHistorySince(w.SinceMs),
			ccxt.WithFetchFundingRateHistoryLimit(int64(c.historyPage)),
			ccxt.WithFetchFundingRateHistoryParams(map[string]any{"until": untilMs}),
		)
	})
}
