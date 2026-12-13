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
// "". Binance answers oldest first, and newest first of all where no start is
// given (see restOfInstant).
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	var which []ccxt.FetchFundingRateHistoryOptions
	if symbol != "" {
		which = append(which, ccxt.WithFetchFundingRateHistorySymbol(symbol))
	}
	api, err := c.history.For(symbol)
	if err != nil {
		return nil, err
	}
	fetch := func(limit int, untilMs int64, from ...ccxt.FetchFundingRateHistoryOptions) ([]ccxt.FundingRateHistory, error) {
		return api.FetchFundingRateHistory(slices.Concat(which, from, []ccxt.FetchFundingRateHistoryOptions{
			ccxt.WithFetchFundingRateHistoryLimit(int64(limit)),
			ccxt.WithFetchFundingRateHistoryParams(map[string]any{"until": untilMs}),
		})...)
	}
	return ccxtutil.ReadOldestFirst(ctx, w, c.historyPage,
		func(sinceMs int64) ([]ccxt.FundingRateHistory, error) {
			return fetch(c.historyPage, w.UntilMs, ccxt.WithFetchFundingRateHistorySince(sinceMs))
		},
		func(atMs int64, oldest []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
			// One row fewer than a page: see restOfInstant.
			newest, err := fetch(c.historyPage-1, atMs)
			if err != nil {
				return nil, err
			}
			return restOfInstant(atMs, oldest, newest)
		})
}

// restOfInstant returns the rows of atMs among newest, once they are known to
// hold every row of that time that oldest, a full page of it, does not. About
// 830 contracts settle together at 00:00 UTC, and a page holds 1000 rows.
//
// Binance orders the rows of one time by its own symbol and takes no offset.
// Asked for an end and no start it answers with the newest rows up to the end,
// so the two pages read such a time from both its ends. They are all of it when
// newest reaches back to the last contract of oldest. newest is asked for one row
// fewer than a page, so that a venue that answered both requests with the same
// rows does not pass. Anything else is an error: a partial answer would be
// stored as the missing contracts having paid nothing.
func restOfInstant(atMs int64, oldest, newest []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
	// CCXT sorts by time only, and not stably, so the last contract is found by
	// its symbol.
	var last string
	for _, row := range oldest {
		last = max(last, nativeSymbol(row))
	}
	newest = slices.DeleteFunc(newest, func(row ccxt.FundingRateHistory) bool {
		return row.Timestamp == nil || *row.Timestamp != atMs
	})
	if last == "" || !slices.ContainsFunc(newest, func(row ccxt.FundingRateHistory) bool { return nativeSymbol(row) == last }) {
		return nil, fmt.Errorf("the newest %d rows of that time do not reach back to %q, so some may be in neither", len(newest), last)
	}
	return newest, nil
}

// nativeSymbol is the contract of a row as Binance names it.
func nativeSymbol(row ccxt.FundingRateHistory) string {
	symbol, _ := row.Info["symbol"].(string)
	return symbol
}
