package htx

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPageMax is the most rows HTX returns in one page of funding history:
// the newest of the window.
const historyPageMax = 100

var _ base.FundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("htx fetch funding history %s: %w", symbol, err)
	}
	rows, err := c.historyRows(ctx, symbol, w)
	if err != nil {
		return nil, fmt.Errorf("htx fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("htx fetch funding history %s: %w", symbol, err)
	}
	return settlements, nil
}

// historyRows reads symbol's rows of w, newest page first. HTX's end_time is the
// first millisecond left out, and CCXT has no name of its own for it.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	api, err := c.history.For(symbol)
	if err != nil {
		return nil, err
	}
	return ccxtutil.ReadNewestFirst(ctx, w, c.historyPage, func(untilMs int64) ([]ccxt.FundingRateHistory, error) {
		return api.FetchFundingRateHistory(
			ccxt.WithFetchFundingRateHistorySymbol(symbol),
			ccxt.WithFetchFundingRateHistorySince(w.SinceMs),
			ccxt.WithFetchFundingRateHistoryLimit(int64(c.historyPage)),
			ccxt.WithFetchFundingRateHistoryParams(map[string]any{"end_time": untilMs + 1}),
		)
	})
}
