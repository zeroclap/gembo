package hyperliquid

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPageMax is the most rows Hyperliquid returns in one page of funding
// history.
const historyPageMax = 500

var _ base.FundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch funding history %s: %w", symbol, err)
	}
	venue, ok := ccxtutil.VenueSymbol(exchangeID, symbol)
	if !ok {
		return nil, fmt.Errorf("hyperliquid fetch funding history %s: no contract of that name", symbol)
	}
	rows, err := c.historyRows(ctx, venue, w)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch funding history %s: %w", symbol, err)
	}
	for i := range settlements {
		settlements[i].Symbol = symbol
	}
	return settlements, nil
}

// historyRows reads the rows of w for the contract CCXT calls symbol. Hyperliquid answers oldest first from
// the start asked for, a page at a time, and a contract has one row per
// settlement, so no page of one contract's rows can be all of one time.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	api, err := c.history.For(symbol)
	if err != nil {
		return nil, err
	}
	return ccxtutil.ReadOldestFirst(ctx, w, c.historyPage,
		func(sinceMs int64) ([]ccxt.FundingRateHistory, error) {
			return api.FetchFundingRateHistory(
				ccxt.WithFetchFundingRateHistorySymbol(symbol),
				ccxt.WithFetchFundingRateHistorySince(sinceMs),
				ccxt.WithFetchFundingRateHistoryLimit(int64(c.historyPage)),
				ccxt.WithFetchFundingRateHistoryParams(map[string]any{"until": w.UntilMs}),
			)
		},
		func(atMs int64, _ []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
			return nil, fmt.Errorf("a whole page of one contract's rows is at %d", atMs)
		})
}
