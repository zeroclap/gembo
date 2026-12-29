package whitebit

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPageMax is the most rows WhiteBIT returns in one page of funding history.
const historyPageMax = 100

var _ base.FundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch funding history %s: %w", symbol, err)
	}
	rows, err := c.historyRows(ctx, symbol, w)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch funding history %s: %w", symbol, err)
	}
	return settlements, nil
}

// historyRows reads symbol's rows of w. WhiteBIT answers newest first, and a
// window holding more than a page is cut at its oldest end, so it is read back
// from the end. The end is sent as endDate, in seconds: CCXT 4.5.92 sends its
// own "until" as until_timestamp, which the venue ignores, and would answer
// every page with the newest rows of all.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	api, err := c.history.For(symbol)
	if err != nil {
		return nil, err
	}
	return ccxtutil.ReadNewestFirst(ctx, w, c.historyPage,
		func(untilMs int64) ([]ccxt.FundingRateHistory, error) {
			return api.FetchFundingRateHistory(
				ccxt.WithFetchFundingRateHistorySymbol(symbol),
				ccxt.WithFetchFundingRateHistorySince(w.SinceMs),
				ccxt.WithFetchFundingRateHistoryLimit(int64(c.historyPage)),
				ccxt.WithFetchFundingRateHistoryParams(map[string]any{"endDate": untilMs / 1000}),
			)
		})
}
