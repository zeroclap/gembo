package binance

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// ledgerFetchLimit is the most rows Binance's income history returns for one
// request.
const ledgerFetchLimit = 1000

// Binance income types that are a part of a position's P&L. Any other type, a
// transfer or a bonus, moves the balance without belonging to a position.
const (
	incomeRealizedPnL = "REALIZED_PNL"
	incomeCommission  = "COMMISSION"
	incomeFundingFee  = "FUNDING_FEE"
)

// FetchLedger returns one page of the account's USDⓈ-M futures income history
// (GET /fapi/v1/income). Binance answers for the seven days from the start time.
func (c *Client) FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	params := map[string]any{"type": "swap", "subType": "linear"}
	if !q.Until.IsZero() {
		params["until"] = q.Until.UnixMilli()
	}
	opts := []ccxt.FetchLedgerOptions{
		ccxt.WithFetchLedgerLimit(ledgerFetchLimit),
		ccxt.WithFetchLedgerParams(params),
	}
	if !q.Since.IsZero() {
		opts = append(opts, ccxt.WithFetchLedgerSince(q.Since.UnixMilli()))
	}
	rows, err := c.api.FetchLedger(opts...)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("binance fetch ledger: %w", err)
	}
	return base.LedgerPage{
		Entries: mapLedger(rows, c.unifiedSymbol),
		Full:    len(rows) >= ledgerFetchLimit,
	}, nil
}

// unifiedSymbol is the CCXT symbol of a USDⓈ-M contract's market ID.
func (c *Client) unifiedSymbol(marketID string) string {
	if m := c.api.SafeMarket(marketID, nil, "", "swap"); m != nil {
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
func mapLedger(rows []ccxt.LedgerEntry, symbolOf func(string) string) []base.LedgerEntry {
	out := make([]base.LedgerEntry, 0, len(rows))
	for _, row := range rows {
		info := row.Info
		if row.Timestamp == nil || info == nil {
			continue
		}
		rowType := base.InfoString(info, "incomeType")
		income, ok := base.InfoDecimal(info, "income")
		if rowType == "" || !ok || base.InfoString(info, "income") == "" {
			continue
		}
		e := base.LedgerEntry{
			Type:      rowType,
			Currency:  base.FirstNonEmpty(ccxtutil.DerefString(row.Currency), base.InfoString(info, "asset")),
			Change:    income,
			TradeID:   base.InfoString(info, "tradeId"),
			Timestamp: time.UnixMilli(*row.Timestamp).UTC(),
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
		// tranId is the venue's transaction ID; a trade's P&L and commission are
		// told apart by their type and trade ID, so no two rows share a key.
		if tran := base.InfoString(info, "tranId"); tran != "" {
			e.Key = tran + ":" + rowType + ":" + e.TradeID
		} else {
			e.Key = base.LedgerKey(info)
		}
		out = append(out, e)
	}
	return out
}
