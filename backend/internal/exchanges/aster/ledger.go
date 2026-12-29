package aster

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// ledgerFetchLimit is the most rows Aster's income history returns for one
// request.
const ledgerFetchLimit = 1000

// Aster income types that are a part of a position's P&L. Any other type, a
// transfer or a rebate, moves the balance without belonging to a position.
const (
	incomeRealizedPnL = "REALIZED_PNL"
	incomeCommission  = "COMMISSION"
	incomeFundingFee  = "FUNDING_FEE"
)

// FetchLedger returns one page of the account's futures income history
// (GET /fapi/v3/income). It is read here and not with CCXT's FetchLedger, which
// reads a reply that is not a list as an account with no rows, and the span would
// count as read.
func (c *Client) FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return base.LedgerPage{}, fmt.Errorf("aster fetch ledger: %w", err)
	}
	params := map[string]any{"limit": ledgerFetchLimit}
	if !q.Since.IsZero() {
		params["startTime"] = q.Since.UnixMilli()
	}
	if !q.Until.IsZero() {
		params["endTime"] = q.Until.UnixMilli()
	}
	res := <-c.api.FapiPrivateGetV3Income(params)
	rows, err := rowsOf(res.Raw, res.Err)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("aster fetch ledger: %w", err)
	}
	return base.LedgerPage{
		Entries: mapLedger(rows, c.unifiedSymbol),
		Full:    len(rows) >= ledgerFetchLimit,
	}, nil
}

// unifiedSymbol is the CCXT symbol of a perpetual's market ID.
func (c *Client) unifiedSymbol(marketID string) string {
	if m := c.api.SafeMarket(marketID, nil, "", swapType); m != nil {
		if s, _ := m["symbol"].(string); s != "" {
			return s
		}
	}
	return marketID
}

// mapLedger converts income history rows. Each row is one kind of income and
// carries a signed amount: a commission paid is negative. The income history
// states a trade ID for a trade's P&L and commission, and no order ID. A row
// that cannot be read is dropped, so that the caller sees the ledger as
// incomplete and not as zero.
func mapLedger(rows []map[string]any, symbolOf func(string) string) []base.LedgerEntry {
	out := make([]base.LedgerEntry, 0, len(rows))
	for _, info := range rows {
		rowType := base.InfoString(info, "incomeType")
		income, ok := base.InfoDecimal(info, "income")
		if rowType == "" || !ok || base.InfoString(info, "income") == "" {
			continue
		}
		ms, err := strconv.ParseInt(base.InfoString(info, "time"), 10, 64)
		if err != nil || ms <= 0 {
			continue
		}
		e := base.LedgerEntry{
			Type:      rowType,
			Currency:  base.InfoString(info, "asset"),
			Change:    income,
			TradeID:   base.InfoString(info, "tradeId"),
			Timestamp: time.UnixMilli(ms).UTC(),
			Raw:       base.RawInfo(info),
		}
		if id := base.InfoString(info, "symbol"); id != "" {
			e.Symbol = symbolOf(id)
		}
		switch rowType {
		case incomeRealizedPnL:
			e.PricePnL = income
		case incomeCommission:
			e.Fee = income
		case incomeFundingFee:
			e.Funding = income
		}
		// Aster says tranId is unique within one income type.
		if tran := base.InfoString(info, "tranId"); tran != "" {
			e.Key = tran + ":" + rowType + ":" + e.TradeID
		} else {
			e.Key = base.LedgerKey(info)
		}
		out = append(out, e)
	}
	return out
}
