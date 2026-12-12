package replay

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// allContractsVenue is the venue whose live adapter reads every contract's
// funding history in one call (base.AllFundingHistoryReader).
const allContractsVenue = "binance"

// Adapter is c offering what the venue's live adapter offers: for Binance, the
// funding history of every contract in one call as well.
func (c *Client) Adapter() base.Exchange {
	if c.id == allContractsVenue {
		return allContracts{c}
	}
	return c
}

type allContracts struct{ *Client }

// AllFundingSettlements implements base.AllFundingHistoryReader with every
// recorded symbol.
func (c allContracts) AllFundingSettlements(_ context.Context, since, until time.Time) ([]domain.FundingSettlement, error) {
	var rows []ccxt.FundingRateHistory
	for _, symbol := range sortedKeys(c.fx.History) {
		rows = append(rows, c.fx.History[symbol]...)
	}
	return c.settlements("all contracts", rows, since, until)
}

// FundingSettlements implements base.FundingHistoryReader with the recorded
// rows of symbol. A symbol with no recording is an error: an empty answer would
// say that the venue paid nothing.
func (c *Client) FundingSettlements(_ context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	rows, ok := c.fx.History[symbol]
	if !ok {
		return nil, fmt.Errorf("replay %s: no funding history recorded for %s", c.id, symbol)
	}
	return c.settlements(symbol, rows, since, until)
}

// settlements moves recorded rows to now and maps them as the venue's adapter
// maps its own.
func (c *Client) settlements(what string, rows []ccxt.FundingRateHistory, since, until time.Time) ([]domain.FundingSettlement, error) {
	if c.fx.History == nil {
		return nil, fmt.Errorf("replay %s: the recording has no %s", c.id, historyFile)
	}
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		return nil, fmt.Errorf("replay %s funding history %s: %w", c.id, what, err)
	}
	moved := make([]ccxt.FundingRateHistory, len(rows))
	for i, row := range rows {
		if row.Timestamp != nil && *row.Timestamp > 0 {
			at := *row.Timestamp + c.historyShift.Milliseconds()
			row.Timestamp = &at
		}
		moved[i] = row
	}
	out, err := ccxtutil.MapFundingHistory(moved, c.id, w)
	if err != nil {
		return nil, fmt.Errorf("replay %s funding history %s: %w", c.id, what, err)
	}
	return out, nil
}
