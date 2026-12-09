package bybit

import (
	"context"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// ledgerFetchLimit is the most rows Bybit's transaction log returns for one
// request.
const ledgerFetchLimit = 50

// FetchLedger returns one page of the account's transaction log (v5
// /v5/account/transaction-log), newest rows last.
func (c *Client) FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	opts := []ccxt.FetchLedgerOptions{ccxt.WithFetchLedgerLimit(ledgerFetchLimit)}
	if !q.Since.IsZero() {
		opts = append(opts, ccxt.WithFetchLedgerSince(q.Since.UnixMilli()))
	}
	params := map[string]any{}
	if !q.Until.IsZero() {
		params["endTime"] = q.Until.UnixMilli()
	}
	if len(params) > 0 {
		opts = append(opts, ccxt.WithFetchLedgerParams(params))
	}
	rows, err := c.api.FetchLedger(opts...)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("bybit fetch ledger: %w", err)
	}
	return base.LedgerPage{
		Entries: mapLedger(rows, c.unifiedSymbol),
		Full:    len(rows) >= ledgerFetchLimit,
	}, nil
}

// unifiedSymbol is the CCXT symbol of a linear contract's market ID.
func (c *Client) unifiedSymbol(marketID string) string {
	if m := c.api.SafeMarket(marketID, nil, "", "swap"); m != nil {
		if s, _ := m["symbol"].(string); s != "" {
			return s
		}
	}
	return marketID
}

// mapLedger converts the rows of a v5 transaction log. A row splits as the venue
// documents it: change = cashFlow + funding - fee, with cashFlow the realized
// P&L of a closing trade and fee positive when paid. Anything left of change
// after them is not a position's (a transfer, say). A row that cannot be read is
// dropped, so that the caller sees the ledger as incomplete and not as zero.
func mapLedger(rows []ccxt.LedgerEntry, symbolOf func(string) string) []base.LedgerEntry {
	out := make([]base.LedgerEntry, 0, len(rows))
	for _, row := range rows {
		info := row.Info
		if row.Timestamp == nil || info == nil {
			continue
		}
		rowType := base.InfoString(info, "type")
		change, okChange := base.InfoDecimal(info, "change")
		cashFlow, okCash := base.InfoDecimal(info, "cashFlow")
		funding, okFunding := base.InfoDecimal(info, "funding")
		fee, okFee := base.InfoDecimal(info, "fee")
		if rowType == "" || !okChange || !okCash || !okFunding || !okFee || base.InfoString(info, "change") == "" {
			continue
		}

		// A market ID names the contract only for the linear category: a spot row
		// of the same ID is another market.
		symbol := ""
		if id := base.InfoString(info, "symbol"); id != "" {
			symbol = id
			if base.InfoString(info, "category") == "linear" {
				symbol = symbolOf(id)
			}
		}
		key := ccxtutil.DerefString(row.Id)
		if key == "" {
			key = base.LedgerKey(info)
		}
		out = append(out, base.LedgerEntry{
			Key:           key,
			Type:          rowType,
			Symbol:        symbol,
			Currency:      base.FirstNonEmpty(ccxtutil.DerefString(row.Currency), base.InfoString(info, "currency")),
			Change:        change,
			PricePnL:      cashFlow,
			Funding:       funding,
			Fee:           fee.Neg(),
			OrderID:       base.InfoString(info, "orderId"),
			TradeID:       base.InfoString(info, "tradeId"),
			ClientOrderID: base.InfoString(info, "orderLinkId"),
			Timestamp:     time.UnixMilli(*row.Timestamp).UTC(),
			Raw:           base.RawInfo(info),
		})
	}
	return out
}
