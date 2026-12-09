package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// LedgerEntry is a row of a venue's own account ledger (issue #70), stored for
// the credential it was read with. Every amount is signed as it moves the
// balance: a fee paid is negative, funding received is positive.
type LedgerEntry struct {
	UserID       string `json:"user_id"`
	CredentialID string `json:"credential_id"`
	ExchangeID   string `json:"exchange_id"`

	// Key identifies the row on its account.
	Key      string `json:"key"`
	Type     string `json:"type"`   // the venue's own type of the row
	Symbol   string `json:"symbol"` // unified; empty for a row that belongs to no market
	Currency string `json:"currency"`

	Change   decimal.Decimal `json:"change"` // what the row did to the balance
	PricePnL decimal.Decimal `json:"price_pnl"`
	Funding  decimal.Decimal `json:"funding"`
	Fee      decimal.Decimal `json:"fee"`

	OrderID       string `json:"order_id,omitempty"`
	TradeID       string `json:"trade_id,omitempty"`
	ClientOrderID string `json:"client_order_id,omitempty"`

	At  time.Time       `json:"at"`
	Raw json.RawMessage `json:"raw,omitempty"`
}

// Other is what the row moved that is neither price P&L, funding nor a fee: a
// transfer, a bonus. None of it is a position's.
func (e LedgerEntry) Other() decimal.Decimal {
	return e.Change.Sub(e.PricePnL).Sub(e.Funding).Sub(e.Fee)
}

// LedgerCoverage is the span of a credential's ledger that has been read whole:
// every row the venue holds between From and To is stored. A reconciliation
// compares a position with the ledger only where this covers it, because a row
// that was never read looks like a difference that is not one.
type LedgerCoverage struct {
	UserID       string    `json:"user_id"`
	CredentialID string    `json:"credential_id"`
	ExchangeID   string    `json:"exchange_id"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Covers reports whether the span from..to lies within what was read.
func (c LedgerCoverage) Covers(from, to time.Time) bool {
	return !c.From.IsZero() && !from.Before(c.From) && !to.After(c.To)
}

// EquityReason says why an equity snapshot was taken.
type EquityReason string

const (
	EquityReasonOpen     EquityReason = "open"     // a position was opened on the credential
	EquityReasonClose    EquityReason = "close"    // a position was closed on the credential
	EquityReasonPeriodic EquityReason = "periodic" // the account was looked at on a timer
)

// EquitySnapshot is the balance of one credential in its settle currency at a
// point in time (issue #70). Whether it holds the P&L of open positions depends
// on the venue, so a snapshot says how many of Gembo's positions were open on the
// credential: with none, the balance is realized money only.
type EquitySnapshot struct {
	ID           string `json:"id"`
	UserID       string `json:"user_id"`
	CredentialID string `json:"credential_id"`
	ExchangeID   string `json:"exchange_id"`

	TakenAt    time.Time    `json:"taken_at"`
	Reason     EquityReason `json:"reason"`
	PositionID string       `json:"position_id,omitempty"` // for open and close

	Currency string          `json:"currency"`
	Total    decimal.Decimal `json:"total"`
	Free     decimal.Decimal `json:"free"`
	Used     decimal.Decimal `json:"used"`
	// OpenPositions counts Gembo's positions that held exposure on the credential
	// when the snapshot was taken. A position made by hand is not counted.
	OpenPositions int `json:"open_positions"`
}

// LedgerAccount names a credential whose ledger is read: whose it is and which
// venue it is on.
type LedgerAccount struct {
	UserID       string `json:"user_id"`
	CredentialID string `json:"credential_id"`
	ExchangeID   string `json:"exchange_id"`
	// Currencies are the currencies its positions settle in, which are the ones
	// whose equity is recorded.
	Currencies []string `json:"currencies"`
}
