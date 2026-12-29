package whitebit

// WhiteBIT has no ledger of the collateral account (issue #337), so one is put
// together from what moves it:
//
//   - the fee of each trade, from the executed history;
//   - the price P&L each order realized, from the positions history;
//   - each funding payment, from the funding history;
//   - each transfer into or out of the collateral balance, from the transfer
//     history, which the venue lets only a key with the transfer permission read.
//     Without it, which a key for Gembo should be, the ledger has no transfers
//     and an account's equity change is not explained by it where money was
//     moved.
//
// Not seen on a real account, and taken from the documentation: whether the
// realized P&L a row states is before the fee of its order, which is how it is
// read here. If it is after the fee, a comparison with Gembo's P&L shows a
// difference of the size of the closing fee. Nor is it stated which of a
// position's dates the positions history is filtered by, so it is asked from 30
// days before the span.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	rowFee      = "trade_fee"
	rowPnL      = "realized_pnl"
	rowFunding  = "funding"
	rowTransfer = "transfer"

	collateralBalance = "collateral"

	// positionsLookback is how long before a ledger's span the positions history
	// is asked from.
	positionsLookback = historyWindow
)

// FetchLedger returns the rows of the collateral account between Since and Until,
// oldest first. Full says that some list held more than was read.
func (c *Client) FetchLedger(ctx context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return base.LedgerPage{}, fmt.Errorf("whitebit fetch ledger: %w", err)
	}
	now := time.Now()
	since, until := q.Since, q.Until
	if since.IsZero() {
		since = now.Add(-historyWindow)
	}
	if until.IsZero() || until.After(now) {
		until = now
	}

	var page base.LedgerPage
	deals, full, err := c.deals(ctx, "", since, until)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("whitebit fetch ledger: %w", err)
	}
	page.Full = full
	for _, d := range deals {
		if !d.fee.IsZero() {
			currency := d.feeAsset
			if currency == "" {
				currency = settleCoin
			}
			page.Entries = append(page.Entries, base.LedgerEntry{
				Key: "trade:" + d.market + ":" + d.id, Type: rowFee, Symbol: c.symbolOf(d.market), Currency: currency,
				Change: d.fee.Neg(), Fee: d.fee.Neg(), OrderID: d.orderID, TradeID: d.id,
				ClientOrderID: d.clientOrderID, Timestamp: d.at, Raw: base.RawInfo(d.raw),
			})
		}
	}

	pnl, pnlMarkets, full, err := c.realized(ctx, since, until)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("whitebit fetch ledger: %w", err)
	}
	page.Full = page.Full || full
	page.Entries = append(page.Entries, pnl...)

	markets, err := c.heldMarkets(ctx, deals, pnlMarkets...)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("whitebit fetch ledger: %w", err)
	}
	for _, market := range markets {
		payments, full, err := c.payments(ctx, market, since, until)
		if err != nil {
			return base.LedgerPage{}, fmt.Errorf("whitebit fetch ledger: %w", err)
		}
		page.Full = page.Full || full
		for _, p := range payments {
			page.Entries = append(page.Entries, base.LedgerEntry{
				Key: "funding:" + p.key(), Type: rowFunding, Symbol: c.symbolOf(p.market), Currency: settleCoin,
				Change: p.amount, Funding: p.amount, Timestamp: p.at, Raw: base.RawInfo(p.raw),
			})
		}
	}

	transfers, full, err := c.transfers(ctx, since, until)
	if err != nil {
		return base.LedgerPage{}, fmt.Errorf("whitebit fetch ledger: %w", err)
	}
	page.Full = page.Full || full
	page.Entries = append(page.Entries, transfers...)

	sort.SliceStable(page.Entries, func(i, j int) bool { return page.Entries[i].Timestamp.Before(page.Entries[j].Timestamp) })
	return page, nil
}

// realized lists the price P&L each order realized in a span, from the positions
// history, and the markets that have an event in it.
func (c *Client) realized(ctx context.Context, since, until time.Time) (out []base.LedgerEntry, markets []string, full bool, err error) {
	for page := 0; ; page++ {
		if page >= maxPages {
			return out, markets, true, nil
		}
		rows, err := c.private.list(ctx, pathPositionsHistory, map[string]any{
			"startDate": since.Add(-positionsLookback).Unix(),
			"limit":     rowsPage, "offset": page * rowsPage,
		})
		if err != nil {
			return nil, nil, false, err
		}
		for _, row := range rows {
			market := base.InfoString(row, "market")
			at, ok := secondsTime(row, "modifyDate")
			if market == "" || !ok {
				return nil, nil, false, fmt.Errorf("whitebit %s: %w: an event with no market or time",
					pathPositionsHistory, errUnreadable)
			}
			if !isPerpetual(market) || at.Before(since) || at.After(until) {
				continue
			}
			if !slices.Contains(markets, market) {
				markets = append(markets, market)
			}
			// An event that no order made, or one that realized nothing, as an
			// open does, has no P&L row.
			detail, _ := row["orderDetail"].(map[string]any)
			amount, ok := base.InfoDecimal(detail, "realizedPnl")
			if !ok {
				return nil, nil, false, fmt.Errorf("whitebit %s: %w: a realized P&L that is no number",
					pathPositionsHistory, errUnreadable)
			}
			if amount.IsZero() {
				continue
			}
			orderID := base.InfoString(detail, "id")
			out = append(out, base.LedgerEntry{
				Key:  fmt.Sprintf("pnl:%s:%s:%s", base.InfoString(row, "positionId"), orderID, base.InfoString(row, "modifyDate")),
				Type: rowPnL, Symbol: c.symbolOf(market), Currency: settleCoin,
				Change: amount, PricePnL: amount, OrderID: orderID, Timestamp: at, Raw: base.RawInfo(row),
			})
		}
		if len(rows) < rowsPage {
			return out, markets, false, nil
		}
	}
}

// maxTransferOffset is the largest offset the transfer history takes.
const maxTransferOffset = 10000

// transfers lists what was moved into and out of the collateral balance in a
// span. A key that may not read them gives none.
func (c *Client) transfers(ctx context.Context, since, until time.Time) (out []base.LedgerEntry, full bool, err error) {
	for offset := 0; ; offset += rowsPage {
		if offset > maxTransferOffset || offset/rowsPage >= maxPages {
			return out, true, nil
		}
		reply, err := c.private.object(ctx, pathTransferHistory, map[string]any{"limit": rowsPage, "offset": offset})
		if err != nil {
			var refusal *apiError
			if errors.As(err, &refusal) && (refusal.status == http.StatusUnauthorized || refusal.status == http.StatusForbidden) {
				c.noTransfers.Do(func() {
					c.logger.Warn("the key may not read transfers, so the ledger holds none", "error", err)
				})
				return nil, false, nil
			}
			return nil, false, err
		}
		rows, err := rowsOf(reply["data"])
		if err != nil {
			return nil, false, fmt.Errorf("whitebit %s: %w", pathTransferHistory, err)
		}
		older := false
		for _, row := range rows {
			at, atOK := secondsTime(row, "created_at")
			amount, amountOK := base.InfoDecimal(row, "amount")
			id, currency := base.InfoString(row, "id"), base.InfoString(row, "currency")
			if !atOK || !amountOK || !amount.IsPositive() || id == "" || currency == "" {
				return nil, false, fmt.Errorf("whitebit %s: %w: a transfer lacks its ID, currency, amount or time",
					pathTransferHistory, errUnreadable)
			}
			if at.Before(since) {
				older = true
				continue
			}
			from, to := base.InfoString(row, "from_balance"), base.InfoString(row, "to_balance")
			switch {
			case at.After(until), (from == collateralBalance) == (to == collateralBalance):
				continue
			case from == collateralBalance:
				amount = amount.Neg()
			}
			out = append(out, base.LedgerEntry{
				Key: "transfer:" + id, Type: rowTransfer, Currency: currency, Change: amount,
				Timestamp: at, Raw: base.RawInfo(row),
			})
		}
		if older || len(rows) < rowsPage {
			return out, false, nil
		}
	}
}
