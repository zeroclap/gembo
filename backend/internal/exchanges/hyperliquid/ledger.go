package hyperliquid

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// Types of the ledger's rows that are Gembo's own names: the venue keeps fills and
// funding in lists of their own. A transfer's type is the venue's.
const (
	ledgerFill    = "fill"
	ledgerFunding = "funding"
)

// FetchLedger returns what moved the account's USDC in a span. The venue has no
// one ledger, so this is three lists: the fills, whose price P&L and fee are a
// row, the funding payments, and the deposits, withdrawals and transfers.
//
// Only what the main dex's contracts and transfers did is in it. A spot trade or a
// trade on a builder-deployed dex is not: where it moves the balance Gembo reads,
// it shows as a change nothing explains.
func (c *Client) FetchLedger(_ context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	s := span{since: q.Since, until: q.Until}
	fail := func(err error) (base.LedgerPage, error) {
		return base.LedgerPage{}, fmt.Errorf("hyperliquid fetch ledger: %w", err)
	}
	fills, fillRows, _, err := c.fillsPage(s)
	if err != nil {
		return fail(err)
	}
	payments, fundingRows, _, err := c.paymentsPage(s)
	if err != nil {
		return fail(err)
	}
	transfers, transferRows, err := c.transfersPage(s)
	if err != nil {
		return fail(err)
	}

	entries := make([]base.LedgerEntry, 0, len(fills)+len(payments)+len(transfers))
	for _, f := range fills {
		entries = append(entries, base.LedgerEntry{
			Key: ledgerFill + ":" + f.key(), Type: ledgerFill, Symbol: f.symbol, Currency: settleCoin,
			Change: f.ClosedPnL.Sub(*f.Fee), PricePnL: *f.ClosedPnL, Fee: f.Fee.Neg(),
			OrderID: strconv.FormatInt(f.OrderID, 10), TradeID: strconv.FormatInt(f.TradeID, 10),
			Timestamp: time.UnixMilli(f.Time).UTC(), Raw: f.raw,
		})
	}
	for _, p := range payments {
		entries = append(entries, base.LedgerEntry{
			Key: ledgerFunding + ":" + p.key(), Type: ledgerFunding, Symbol: p.symbol, Currency: settleCoin,
			Change: *p.Delta.USDC, Funding: *p.Delta.USDC,
			Timestamp: time.UnixMilli(p.Time).UTC(), Raw: p.raw,
		})
	}
	return base.LedgerPage{
		Entries: append(entries, transfers...),
		Full:    fillRows >= fillsPageMax || fundingRows >= fundingPageMax || transferRows >= fundingPageMax,
	}, nil
}

// transfer is what is read of a row of userNonFundingLedgerUpdates.
type transfer struct {
	Type            string          `json:"type"`
	USDC            decimal.Decimal `json:"usdc"`
	Fee             decimal.Decimal `json:"fee"`
	FeeToken        string          `json:"feeToken"`
	User            string          `json:"user"`
	Destination     string          `json:"destination"`
	ToPerp          bool            `json:"toPerp"`
	Token           string          `json:"token"`
	Amount          decimal.Decimal `json:"amount"`
	SourceDex       string          `json:"sourceDex"` // "" the main dex, "spot", or a builder's
	DestinationDex  string          `json:"destinationDex"`
	NetWithdrawnUSD decimal.Decimal `json:"netWithdrawnUsd"`
}

// change is what a transfer did to the USDC balance that FetchBalance reads of
// account. shared says that spot and the main dex have one balance. ours is false
// for a row that did not move it: another token, or the spot side of an account
// that keeps the two apart.
func (t transfer) change(account string, shared bool) (change decimal.Decimal, ours bool) {
	sent, received := strings.EqualFold(t.User, account), strings.EqualFold(t.Destination, account)
	// between is the change of a transfer of amount from one place to another.
	between := func(amount decimal.Decimal, from, to bool) (decimal.Decimal, bool) {
		var d decimal.Decimal
		if from {
			d = d.Sub(amount)
			if t.FeeToken == "" || t.FeeToken == settleCoin {
				d = d.Sub(t.Fee)
			}
		}
		if to {
			d = d.Add(amount)
		}
		return d, !d.IsZero()
	}
	switch t.Type {
	case "deposit":
		return t.USDC, true
	case "withdraw":
		// The amount is what arrives: the venue takes its fee on top.
		return t.USDC.Add(t.Fee).Neg(), true
	case "internalTransfer", "subAccountTransfer":
		return between(t.USDC, sent, received)
	case "accountClassTransfer":
		if shared {
			return decimal.Zero, false
		}
		return between(t.USDC, !t.ToPerp, t.ToPerp)
	case "spotTransfer":
		return between(t.Amount, sent && shared && t.Token == settleCoin, received && shared && t.Token == settleCoin)
	case "send":
		read := func(dex string) bool { return t.Token == settleCoin && (dex == "" || shared) }
		return between(t.Amount, sent && read(t.SourceDex), received && read(t.DestinationDex))
	case "rewardsClaim":
		return t.Amount, shared && t.Token == settleCoin
	case "vaultDeposit":
		return t.USDC.Neg(), true
	case "vaultWithdraw":
		return t.NetWithdrawnUSD, sent
	}
	return decimal.Zero, false
}

// transfersPage reads the rows of a span that are neither fills nor funding, and
// says how many rows the reply held.
func (c *Client) transfersPage(s span) (entries []base.LedgerEntry, rows int, err error) {
	var reply []json.RawMessage
	if err := c.askAccount("userNonFundingLedgerUpdates", s.params(), &reply); err != nil {
		return nil, 0, err
	}
	if len(reply) == 0 {
		return nil, 0, nil
	}
	shared, err := c.oneBalance()
	if err != nil {
		return nil, 0, err
	}
	for _, raw := range reply {
		var row struct {
			Time  int64           `json:"time"` // ms
			Hash  string          `json:"hash"`
			Delta json.RawMessage `json:"delta"`
		}
		var t transfer
		err := json.Unmarshal(raw, &row)
		if err == nil {
			err = json.Unmarshal(row.Delta, &t)
		}
		if err != nil || row.Time <= 0 || t.Type == "" {
			return nil, 0, fmt.Errorf("userNonFundingLedgerUpdates: %w: a row lacks its time or type", errUnreadable)
		}
		change, ours := t.change(c.account, shared)
		if !ours {
			continue
		}
		var info map[string]any
		if err := json.Unmarshal(raw, &info); err != nil {
			return nil, 0, fmt.Errorf("userNonFundingLedgerUpdates: %w: %w", errUnreadable, err)
		}
		entries = append(entries, base.LedgerEntry{
			// A hash is of a transaction, which can hold several.
			Key: base.LedgerKey(info), Type: t.Type, Currency: settleCoin, Change: change,
			Timestamp: time.UnixMilli(row.Time).UTC(), Raw: raw,
		})
	}
	return entries, len(reply), nil
}
