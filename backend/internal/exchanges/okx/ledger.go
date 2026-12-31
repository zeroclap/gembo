package okx

import (
	"context"
	"fmt"
	"slices"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// ledgerFetchLimit is the most rows OKX's bills return for one request.
const ledgerFetchLimit = 100

// billFundingFee is the type OKX gives a funding payment in its bills.
const billFundingFee = "8"

// FetchLedger returns one page of the account's bills for perpetual swaps
// (GET /api/v5/account/bills), which OKX keeps for seven days, and one of its
// transfers, which are not among those (issue #374).
func (c *Client) FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	params := map[string]any{"type": "swap"}
	if !q.Until.IsZero() {
		params["until"] = q.Until.UnixMilli()
	}
	opts := []ccxt.FetchLedgerOptions{ccxt.WithFetchLedgerLimit(ledgerFetchLimit)}
	if !q.Since.IsZero() {
		// CCXT does not send the start of the span to OKX, only filters by it, so
		// the venue would answer with its latest rows whatever the span.
		params["begin"] = q.Since.UnixMilli()
		opts = append(opts, ccxt.WithFetchLedgerSince(q.Since.UnixMilli()))
	}
	opts = append(opts, ccxt.WithFetchLedgerParams(params))
	rows, err := c.api.FetchLedger(opts...)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("okx fetch ledger: %w", err)
	}
	transfers, err := c.transferBills(q)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("okx fetch ledger: transfers: %w", err)
	}
	entries := mapLedger(rows, c.unifiedSymbol)
	for _, e := range mapLedger(transfers, c.unifiedSymbol) {
		if !slices.ContainsFunc(entries, func(o base.LedgerEntry) bool { return o.Key == e.Key }) {
			entries = append(entries, e)
		}
	}
	return base.LedgerPage{
		Entries: entries,
		Full:    len(rows) >= ledgerFetchLimit || len(transfers) >= ledgerFetchLimit,
	}, nil
}

// unifiedSymbol is the CCXT symbol of a swap's instrument ID.
func (c *Client) unifiedSymbol(instID string) string {
	if m := c.api.SafeMarket(instID, nil, "-", "swap"); m != nil {
		if s, _ := m["symbol"].(string); s != "" {
			return s
		}
	}
	return instID
}

// mapLedger converts bills. A bill states the balance change, the realized P&L
// and the fee, each signed as it moves the balance: OKX writes a fee paid as a
// negative number. A funding bill carries the payment as its balance change.
//
// An isolated position holds its margin apart from the account, and a bill of
// one states both sides: balChg is what it did to the account and posBalChg what
// it did to the position. A trade moves margin from one to the other, so the
// row's change is the two together, in which the margin cancels out. A cross
// position holds nothing of its own, so its change is balChg alone.
//
// A row that cannot be read is dropped, so that the caller sees the ledger as
// incomplete and not as zero.
func mapLedger(rows []ccxt.LedgerEntry, symbolOf func(string) string) []base.LedgerEntry {
	out := make([]base.LedgerEntry, 0, len(rows))
	for _, row := range rows {
		info := row.Info
		if row.Timestamp == nil || info == nil {
			continue
		}
		billID := base.InfoString(info, "billId")
		rowType := base.InfoString(info, "type")
		change, okChange := base.InfoDecimal(info, "balChg")
		pnl, okPnL := base.InfoDecimal(info, "pnl")
		fee, okFee := base.InfoDecimal(info, "fee")
		okPosition := true
		if base.InfoString(info, "mgnMode") == "isolated" {
			var posChange decimal.Decimal
			posChange, okPosition = base.InfoDecimal(info, "posBalChg")
			change = change.Add(posChange)
		}
		if billID == "" || rowType == "" || !okChange || !okPosition || !okPnL || !okFee || base.InfoString(info, "balChg") == "" {
			continue
		}
		e := base.LedgerEntry{
			Key:           billID,
			Type:          rowType,
			Currency:      base.FirstNonEmpty(ccxtutil.DerefString(row.Currency), base.InfoString(info, "ccy")),
			Change:        change,
			PricePnL:      pnl,
			Fee:           fee,
			OrderID:       base.InfoString(info, "ordId"),
			TradeID:       base.InfoString(info, "tradeId"),
			ClientOrderID: base.InfoString(info, "clOrdId"),
			Timestamp:     time.UnixMilli(*row.Timestamp).UTC(),
			Raw:           base.RawInfo(info),
		}
		if id := base.InfoString(info, "instId"); id != "" {
			e.Symbol = id
			if base.InfoString(info, "instType") == "SWAP" {
				e.Symbol = symbolOf(id)
			}
		}
		if rowType == billFundingFee {
			e.Funding = change.Sub(pnl).Sub(fee)
			e.PricePnL = pnl
		}
		out = append(out, e)
	}
	return out
}
