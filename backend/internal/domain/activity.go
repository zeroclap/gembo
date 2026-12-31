package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// The activity list is everything that changed an account's balances, in one
// list (issue #344): each move of money, the two sides of one transfer as one
// row, and what each day's trading did. internal/pkg/activity puts it together
// from the venues' movements and ledgers.

// ActivityKind is what a row of the activity list is.
type ActivityKind string

const (
	ActivityDeposit    ActivityKind = "deposit"    // into an account, from no account that is known
	ActivityWithdrawal ActivityKind = "withdrawal" // out of an account, to no account that is known
	ActivityWallet     ActivityKind = "wallet"     // between two wallets of one account
	ActivityAccount    ActivityKind = "account"    // between two accounts
	ActivityTrading    ActivityKind = "trading"    // what a day's trading did to an account
)

// ActivityKinds is every kind, in the order they are shown.
var ActivityKinds = []ActivityKind{ActivityDeposit, ActivityWithdrawal, ActivityWallet, ActivityAccount, ActivityTrading}

// MoveOrigin is where a move came from.
type MoveOrigin string

// The origins. A move is made on the exchange unless the operator told Gembo of
// it as a transfer (issue #382), which says why: planned, or to rebalance.
// Arbitrage is kept for an automation that decides on a move (#265).
const (
	OriginExchange    MoveOrigin = "exchange"
	OriginPlanned     MoveOrigin = "planned"
	OriginRebalancing MoveOrigin = "rebalancing"
	OriginArbitrage   MoveOrigin = "arbitrage"
)

// Activity is one row of the activity list.
type Activity struct {
	// ID names a move, to say what it was for. A trading row has none.
	ID   string       `json:"id,omitempty"`
	Kind ActivityKind `json:"kind"`
	At   time.Time    `json:"at"`
	Coin string       `json:"coin"`
	// Amount is what was sent, never negative. Of a trading row it is the result,
	// signed: price P&L, funding and fees.
	Amount decimal.Decimal `json:"amount"`
	// ValueUSD is Amount in USDT or USDC at the time, the two counted one to one,
	// and null when that is not known.
	ValueUSD decimal.NullDecimal `json:"value_usd"`
	// From and To are the user's accounts on each side of a move. Null is outside
	// them, or not known.
	From *ActivityEnd `json:"from"`
	To   *ActivityEnd `json:"to"`
	// Fee is what the move cost, null when no venue states it. A trading row's
	// fees are in Trading.
	Fee     decimal.NullDecimal `json:"fee"`
	FeeCoin string              `json:"fee_coin,omitempty"`
	Status  MovementStatus      `json:"status"`
	Origin  MoveOrigin          `json:"origin,omitempty"`
	// Purpose is what the operator said the move was for.
	Purpose string `json:"purpose,omitempty"`
	// TransferID is the tracked transfer the move is a step of, "" for none.
	TransferID string `json:"transfer_id,omitempty"`
	// Movements are the venues' own records of a move: one, or the sending and the
	// receiving side.
	Movements []Movement `json:"movements,omitempty"`
	// PossibleMatches are the IDs of moves that may be the other side of this one,
	// where more than one fits and so none is joined.
	PossibleMatches []string    `json:"possible_matches,omitempty"`
	Trading         *TradingDay `json:"trading,omitempty"`
}

// ActivityEnd is one side of a move.
type ActivityEnd struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	// Wallet is empty when the venue does not say.
	Wallet string `json:"wallet,omitempty"`
}

// TradingDay is what one account's ledger says trading did in one coin on
// one UTC day.
type TradingDay struct {
	AccountID string `json:"account_id,omitempty"`
	// CredentialID names the key the ledger was read with, when whose account it
	// is is not known.
	CredentialID string          `json:"credential_id,omitempty"`
	ExchangeID   string          `json:"exchange_id"`
	Day          string          `json:"day"`
	PricePnL     decimal.Decimal `json:"price_pnl"`
	Funding      decimal.Decimal `json:"funding"`
	Fee          decimal.Decimal `json:"fee"`
	// Other is what the ledger moved that is none of the three and that no listed
	// move explains: a bonus, or a transfer whose record was not read. It is not
	// part of the row's amount.
	Other decimal.Decimal `json:"other"`
	// Whole says that the day is over and the ledger was read for all of it.
	Whole bool `json:"whole"`
}

// ActivityGap is a period that was not read whole, so that rows may be missing
// from it.
type ActivityGap struct {
	AccountID    string `json:"account_id,omitempty"`
	CredentialID string `json:"credential_id,omitempty"` // when the account is not known
	ExchangeID   string `json:"exchange_id"`
	// Sources are the kinds of rows that may be missing.
	Sources []ActivityKind `json:"sources"`
	From    time.Time      `json:"from"`
	To      time.Time      `json:"to"`
	Reason  string         `json:"reason,omitempty"`
}
