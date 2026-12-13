package binance

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPageMax is the most rows Binance returns in one page of funding history.
const historyPageMax = 1000

var _ base.AllFundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("binance fetch funding history %s: %w", symbol, err)
	}
	rows, err := c.historyRows(ctx, symbol, w)
	if err != nil {
		return nil, fmt.Errorf("binance fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("binance fetch funding history %s: %w", symbol, err)
	}
	return settlements, nil
}

// AllFundingSettlements implements base.AllFundingHistoryReader: without a symbol
// Binance answers for every contract.
func (c *Client) AllFundingSettlements(ctx context.Context, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("binance fetch all funding history: %w", err)
	}
	rows, err := c.historyRows(ctx, "", w)
	if err != nil {
		return nil, fmt.Errorf("binance fetch all funding history: %w", err)
	}
	// CCXT leaves Binance's own id as the symbol of a contract that is not in
	// its market list.
	read := len(rows)
	listed := slices.DeleteFunc(rows, func(row ccxt.FundingRateHistory) bool {
		return !strings.Contains(ccxtutil.DerefString(row.Symbol), ":")
	})
	if unlisted := read - len(listed); unlisted > 0 {
		c.logger.Debug("funding history of contracts not in the market list left out", "rows", unlisted)
	}
	settlements, err := ccxtutil.MapFundingHistory(listed, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("binance fetch all funding history: %w", err)
	}
	return settlements, nil
}

// historyRows reads the rows of w, of symbol, or of every contract when it is
// "". Binance answers oldest first.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	var which []ccxt.FetchFundingRateHistoryOptions
	if symbol != "" {
		which = append(which, ccxt.WithFetchFundingRateHistorySymbol(symbol))
	}
	api, err := c.history.For(symbol)
	if err != nil {
		return nil, err
	}
	return ccxtutil.ReadOldestFirst(ctx, w, c.historyPage, func(sinceMs int64) ([]ccxt.FundingRateHistory, error) {
		return api.FetchFundingRateHistory(append(slices.Clone(which),
			ccxt.WithFetchFundingRateHistorySince(sinceMs),
			ccxt.WithFetchFundingRateHistoryLimit(int64(c.historyPage)),
			ccxt.WithFetchFundingRateHistoryParams(map[string]any{"until": w.UntilMs}),
		)...)
	})
}
