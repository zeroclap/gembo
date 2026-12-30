package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// ReconcileStatus is the verdict of a comparison with a venue's ledger.
type ReconcileStatus string

const (
	// ReconcileMatches: every part agrees with the ledger within the tolerance.
	ReconcileMatches ReconcileStatus = "matches"
	// ReconcileDiffers: a part is off by more than the tolerance.
	ReconcileDiffers ReconcileStatus = "differs"
	// ReconcileIncomplete: Gembo's P&L or the ledger misses something, so no
	// verdict can be given. Issues says what.
	ReconcileIncomplete ReconcileStatus = "incomplete"
)

// ReconcilePart compares one part of a leg's P&L (price_pnl, funding, fees or
// net) as Gembo computed it with what the venue's ledger says. Amounts are in the
// settle currency, signed as they move net P&L: a fee paid is negative.
type ReconcilePart struct {
	Part       string          `json:"part"`
	Gembo      decimal.Decimal `json:"gembo"`
	Ledger     decimal.Decimal `json:"ledger"`
	Difference decimal.Decimal `json:"difference"` // gembo - ledger
	Tolerance  decimal.Decimal `json:"tolerance"`
	Within     bool            `json:"within"`
}

// MatchedEntry is a ledger row that belongs to a position, and how it was
// matched to it: "trade" (by trade ID), "order" (by order ID) or "funding" (by
// symbol and the time the position held the contract).
type MatchedEntry struct {
	LedgerEntry
	MatchedBy string `json:"matched_by"`
	Leg       string `json:"leg"`
}

// LegReconciliation is one leg of a position against its venue's ledger.
type LegReconciliation struct {
	Leg          string `json:"leg"`
	ExchangeID   string `json:"exchange_id"`
	CredentialID string `json:"credential_id"`
	// Currency is the coin the leg settles in, which its parts are in.
	Currency string          `json:"currency"`
	Entries  int             `json:"entries"` // ledger rows matched to the leg
	Parts    []ReconcilePart `json:"parts"`
}

// PositionReconciliation compares a position's P&L with the venues' ledgers
// (issue #70).
type PositionReconciliation struct {
	PositionID string              `json:"position_id"`
	Symbol     string              `json:"symbol"`
	Status     ReconcileStatus     `json:"status"`
	Currency   string              `json:"currency"`
	Legs       []LegReconciliation `json:"legs"`
	// Net compares the position's net P&L, both legs together.
	Net ReconcilePart `json:"net"`
	// Issues says why the verdict is incomplete.
	Issues []string `json:"issues,omitempty"`
	// Notes are what the reader should know about a verdict that is given anyway,
	// such as a fee paid in another currency than the net is in.
	Notes []string `json:"notes,omitempty"`
	// Entries are the ledger rows matched to the position.
	Entries    []MatchedEntry `json:"entries"`
	ComputedAt time.Time      `json:"computed_at"`
}

// AccountReconciliation compares the change of one credential's equity over a
// period with the P&L of the positions that traded on it (issue #70).
type AccountReconciliation struct {
	CredentialID string `json:"credential_id"`
	ExchangeID   string `json:"exchange_id"`
	Currency     string `json:"currency"`

	// From and To are the snapshots the change is taken between.
	From *EquitySnapshot `json:"from,omitempty"`
	To   *EquitySnapshot `json:"to,omitempty"`

	EquityChange decimal.Decimal `json:"equity_change"`
	// PositionNet is the net P&L Gembo computed for the legs on this credential,
	// dated within the period.
	PositionNet decimal.Decimal `json:"position_net"`
	// Moved is what deposits, withdrawals and transfers that the venue lists did to
	// the balance (issue #374).
	Moved decimal.Decimal `json:"moved"`
	// Unowned is what else the ledger moved in the period that belongs to no
	// position of Gembo's: a transfer the venue's lists do not show, the fee of an
	// order Gembo did not send, a bonus.
	Unowned decimal.Decimal `json:"unowned"`
	// Unexplained is what is left of the equity change after all three.
	Unexplained decimal.Decimal `json:"unexplained"`
	Tolerance   decimal.Decimal `json:"tolerance"`

	// Judged is false when no verdict is given; Issues then says why.
	Judged bool            `json:"judged"`
	Status ReconcileStatus `json:"status"`
	Issues []string        `json:"issues,omitempty"`

	// UnownedEntries are the ledger rows behind Unowned.
	UnownedEntries []LedgerEntry `json:"unowned_entries"`
	// MovedEntries are the ledger rows behind Moved.
	MovedEntries []MovedEntry `json:"moved_entries"`
}

// MovedEntry is a ledger row that is a movement the venue lists.
type MovedEntry struct {
	LedgerEntry
	MovementID string       `json:"movement_id"`
	Kind       MovementKind `json:"kind"`
}

// LedgerReconciliation is the whole report for a period: every credential that
// traded, and every position that does not match its ledger.
type LedgerReconciliation struct {
	From string `json:"from,omitempty"` // first UTC day, inclusive
	To   string `json:"to,omitempty"`   // last UTC day, inclusive

	Accounts []AccountReconciliation `json:"accounts"`
	// Positions lists the positions closed in the period whose verdict is not
	// "matches".
	Positions []PositionReconciliation `json:"positions"`
	// Matching, Differing and Incomplete count the positions closed in the period
	// by verdict.
	Matching   int       `json:"matching"`
	Differing  int       `json:"differing"`
	Incomplete int       `json:"incomplete"`
	ComputedAt time.Time `json:"computed_at"`
}
