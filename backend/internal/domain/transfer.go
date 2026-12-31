package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// A transfer is a move of money from one of a user's accounts to another, as
// planned and as followed (issue #382, phase 2 of #344). One made by hand has no
// Send: the operator makes each step at the venue, and Gembo matches what the
// venues list with what was planned. One that Gembo sends, within a venue, has a
// Send (issue #384).

// TransferStatus is where a tracked transfer is.
type TransferStatus string

// The statuses.
const (
	TransferWaiting   TransferStatus = "waiting"   // nothing of it has been seen
	TransferSent      TransferStatus = "sent"      // it left, and has not been seen to arrive
	TransferCredited  TransferStatus = "credited"  // it arrived
	TransferCancelled TransferStatus = "cancelled" // the operator stopped following it
	TransferExpired   TransferStatus = "expired"   // nothing of it was seen in time
)

// Open says whether the transfer is still followed.
func (s TransferStatus) Open() bool { return s == TransferWaiting || s == TransferSent }

// TransferStepKind is what one step of a transfer is.
type TransferStepKind string

// The kinds.
const (
	TransferStepWallet  TransferStepKind = "wallet"  // between wallets of one account
	TransferStepAccount TransferStepKind = "account" // between accounts at one venue
	TransferStepChain   TransferStepKind = "chain"   // a withdrawal over a network
	// TransferStepBridge is a wallet venue's own deposit or withdrawal, from or
	// to the user's main wallet.
	TransferStepBridge TransferStepKind = "bridge"
)

// TransferStepStatus is where one step is. A step of a plan is planned.
type TransferStepStatus string

// The step statuses.
const (
	StepPlanned  TransferStepStatus = "planned"
	StepSent     TransferStepStatus = "sent"
	StepCredited TransferStepStatus = "credited"
)

// What shows that a transfer arrived.
const (
	// ProofVenue is a record of the venue where the money arrived.
	ProofVenue = "venue"
	// ProofOperator is the operator's word, for a venue that lists no record.
	ProofOperator = "operator"
)

// TransferEnd is an account, and one of its wallets or "" for any, at one end of
// a transfer or of a step. An account Gembo does not have, such as a master
// account that is not connected, has no AccountID.
type TransferEnd struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	Wallet     string `json:"wallet"`
}

// TransferStep is one action the operator takes at a venue.
type TransferStep struct {
	N    int              `json:"n"`
	Kind TransferStepKind `json:"kind"`
	From TransferEnd      `json:"from"`
	To   TransferEnd      `json:"to"`
	// Network, NetworkName, Chain and Contract are of a chain step: Chain is the
	// sending venue's own name of the network.
	Network     string `json:"network"`
	NetworkName string `json:"network_name"`
	Chain       string `json:"chain"`
	Contract    string `json:"contract"`
	// Address and Tag are where to send it, "" when Gembo has not read them.
	Address  string `json:"address"`
	Tag      string `json:"tag"`
	NeedsTag bool   `json:"needs_tag"`
	// Instruction says what to do.
	Instruction string `json:"instruction"`
	// Amount is what the step moves, in the transfer's coin.
	Amount decimal.Decimal `json:"amount"`
	// Followed says whether Gembo looks for the step in the venues' records: a
	// step that crosses no account is not needed to tell that money arrived.
	Followed bool               `json:"followed"`
	Status   TransferStepStatus `json:"status"`
	// MovementIDs are the movements the step was matched with.
	MovementIDs []string   `json:"movement_ids"`
	SentAt      *time.Time `json:"sent_at"`
	CreditedAt  *time.Time `json:"credited_at"`
}

// Transfer is a move the operator told Gembo about, followed until it arrives.
type Transfer struct {
	ID     string `json:"id"`
	UserID string `json:"-"`
	Coin   string `json:"coin"`
	// Amount is what leaves the source account, the fee included.
	Amount decimal.Decimal `json:"amount"`
	From   TransferEnd     `json:"from"`
	To     TransferEnd     `json:"to"`
	// Network is that of its chain step, "" without one.
	Network string `json:"network"`
	// Origin is why the move was made, and Purpose what the operator says it is
	// for.
	Origin  MoveOrigin     `json:"origin"`
	Purpose string         `json:"purpose"`
	Status  TransferStatus `json:"status"`
	// PlannedFee and PlannedArrives are what was planned, null where the venue
	// stated no fee. ActualFee and Arrived are what the venues' records say, null
	// where they do not.
	PlannedFee     decimal.NullDecimal `json:"planned_fee"`
	PlannedArrives decimal.NullDecimal `json:"planned_arrives"`
	ActualFee      decimal.NullDecimal `json:"actual_fee"`
	Arrived        decimal.NullDecimal `json:"arrived"`
	// Proof says what shows that it arrived, "" until it has.
	Proof string `json:"proof"`
	// Notes are what the plan could not say when the transfer was declared.
	Notes []string `json:"notes"`
	// Candidates are movements that fit it, when more than one does or one fits
	// several transfers: none is taken until the operator says which.
	Candidates []string       `json:"candidates"`
	Steps      []TransferStep `json:"steps"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	// ExpiresAt is when a transfer of which nothing was seen stops being
	// followed.
	ExpiresAt  time.Time  `json:"expires_at"`
	SentAt     *time.Time `json:"sent_at"`
	CreditedAt *time.Time `json:"credited_at"`
	// Send is what Gembo sends of it (issue #384), nil for a move made by hand.
	// It is stored beside the transfer and not in it.
	Send *Send `json:"send,omitempty"`
}

// RebalanceSettings is how a user wants one coin spread over venues (issue #382).
// It moves nothing.
type RebalanceSettings struct {
	UserID string `json:"-"`
	Coin   string `json:"coin"`
	// Targets are the percentage of the total each venue should hold, adding up to
	// 100. A venue that is not named is outside the rebalance.
	Targets map[string]decimal.Decimal `json:"targets"`
	// The buffer a venue holds over the margin of its positions: the larger of a
	// fixed amount and a percentage of that margin.
	BufferAmount decimal.Decimal `json:"buffer_amount"`
	BufferPct    decimal.Decimal `json:"buffer_pct"`
	// A venue has drifted when its gap passes both: a percentage of the total,
	// and an amount.
	DriftPct    decimal.Decimal `json:"drift_pct"`
	DriftAmount decimal.Decimal `json:"drift_amount"`
	UpdatedAt   time.Time       `json:"updated_at"`
}
