package bitget

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// historyPage is the number of rows asked for in one page of funding history:
// the most Bitget documents.
const historyPage = 100

var _ base.FundingHistoryReader = (*Client)(nil)

// FundingSettlements implements base.FundingHistoryReader.
func (c *Client) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("bitget fetch funding history %s: %w", symbol, err)
	}
	rows, err := c.historyRows(ctx, symbol, w)
	if err != nil {
		return nil, fmt.Errorf("bitget fetch funding history %s: %w", symbol, err)
	}
	settlements, err := ccxtutil.MapFundingHistory(rows, exchangeID, w)
	if err != nil {
		return nil, fmt.Errorf("bitget fetch funding history %s: %w", symbol, err)
	}
	return settlements, nil
}

// historyRows reads symbol's rows of w and what else their pages hold. The call
// takes no span: it is read page by page, newest first.
func (c *Client) historyRows(ctx context.Context, symbol string, w ccxtutil.HistoryWindow) ([]ccxt.FundingRateHistory, error) {
	api, err := c.history.For(symbol)
	if err != nil {
		return nil, err
	}
	return ccxtutil.ReadNumberedPages(ctx, w, &c.historyOrder, func(pageNo int) ([]ccxt.FundingRateHistory, error) {
		// No "since": CCXT would not send it, and would drop rows with it.
		return api.FetchFundingRateHistory(
			ccxt.WithFetchFundingRateHistorySymbol(symbol),
			ccxt.WithFetchFundingRateHistoryLimit(historyPage),
			ccxt.WithFetchFundingRateHistoryParams(map[string]any{"pageNo": pageNo}),
		)
	})
}
