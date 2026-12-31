package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Moves of money that Gembo sends between wallets and between accounts of one
// venue (issue #384, phase 3 of #344). The move is a Transfer; what is sent of it
// are its steps, one call to the venue each, which only wallet-manager makes.

// SendState is where the sending of a transfer is.
type SendState string

// The states.
const (
	SendApproved  SendState = "approved" // the next step waits for wallet-manager
	SendSending   SendState = "sending"  // a step is at the venue
	SendStopped   SendState = "stopped"  // nothing more is sent until the user says
	SendDone      SendState = "done"
	SendCancelled SendState = "cancelled"
)

// SendStepState is where one call to a venue is.
type SendStepState string

// The states. A step is claimed before it is sent, and is never sent again by
// itself.
const (
	SendPlanned    SendStepState = "planned"
	SendSubmitting SendStepState = "submitting" // claimed: the call may be under way
	SendSubmitted  SendStepState = "submitted"  // the venue has it and has not finished
	SendUnknown    SendStepState = "unknown"    // whether it happened cannot be told
	SendCredited   SendStepState = "credited"
	SendFailed     SendStepState = "failed" // nothing moved
)

// InFlight says whether the money of the step may be on its way.
func (s SendStepState) InFlight() bool {
	return s == SendSubmitting || s == SendSubmitted || s == SendUnknown
}

// SendStep is one call to a venue of a transfer that Gembo sends.
type SendStep struct {
	ID            string           `json:"id"`
	N             int              `json:"n"`
	Kind          TransferStepKind `json:"kind"`
	ExchangeID    string           `json:"exchange_id"`
	FromAccountID string           `json:"from_account_id"`
	FromWallet    string           `json:"from_wallet"`
	ToAccountID   string           `json:"to_account_id"`
	ToWallet      string           `json:"to_wallet"`
	Amount        decimal.Decimal  `json:"amount"`
	// KeyAccountID is the account whose transfer key sends it.
	KeyAccountID string        `json:"key_account_id"`
	State        SendStepState `json:"state"`
	Attempts     int           `json:"attempts"`
	// ClientID is our id of the call and VenueID the venue's.
	ClientID string `json:"-"`
	VenueID  string `json:"venue_id"`
	// Reason is a code of ours that says why it failed or is not known, and Proof
	// what shows that it arrived: the venue's answer or the operator's word.
	Reason     string     `json:"reason"`
	Proof      string     `json:"proof"`
	ClaimedAt  *time.Time `json:"claimed_at"`
	SentAt     *time.Time `json:"sent_at"`
	CreditedAt *time.Time `json:"credited_at"`
}

// Send is the sending of a transfer by Gembo. A transfer made by hand has none.
type Send struct {
	State SendState `json:"state"`
	// Reason is the code of why it waits or stopped, "" when neither.
	Reason string `json:"reason"`
	// ApprovedAt is when the user last confirmed it, and ApprovedUntil when that
	// runs out: after it nothing is sent until it is confirmed again.
	ApprovedAt    *time.Time `json:"approved_at"`
	ApprovedUntil *time.Time `json:"approved_until"`
	// ReservedAt is when its amount was first counted against the caps.
	ReservedAt *time.Time `json:"reserved_at"`
	Steps      []SendStep `json:"steps"`
	// Events are what happened to the move, oldest first. A change appends one
	// with no ID, and the store keeps it.
	Events []SendEvent `json:"events"`
	// Notes are what the user is to be told of a change, stored with it.
	Notes []Notification `json:"-"`
}

// MoneyAt is where the money of a transfer is: the far end of the last step that
// arrived, or the near end of the first. sure is false while a step may be on
// its way.
func (s Send) MoneyAt() (end TransferEnd, sure bool) {
	sure = true
	for i, st := range s.Steps {
		if i == 0 {
			end = TransferEnd{AccountID: st.FromAccountID, ExchangeID: st.ExchangeID, Wallet: st.FromWallet}
		}
		if st.State == SendCredited {
			end = TransferEnd{AccountID: st.ToAccountID, ExchangeID: st.ExchangeID, Wallet: st.ToWallet}
		}
		if st.State.InFlight() {
			sure = false
		}
	}
	return end, sure
}

// InternalMove is one call to a venue that moves a coin between wallets of an
// account, or between accounts at the venue.
type InternalMove struct {
	Kind                 TransferStepKind // wallet or account
	Coin                 string
	Amount               decimal.Decimal
	FromWallet, ToWallet string
	// Of a move between accounts: the venue's ids of both, the names it calls
	// them by where it takes names (an email, a sub-account name), and which is
	// the master account.
	FromUID, ToUID       string
	FromName, ToName     string
	FromMaster, ToMaster bool
	// ByMaster says that the key that sends it is the master account's.
	ByMaster bool
	// ClientID is our id of the call, VenueID the venue's once it gave one, and
	// SentAt when it was first sent. Known are the venue's ids of other moves,
	// which a lookup that has no id of ours leaves out.
	ClientID, VenueID string
	SentAt            time.Time
	Known             []string
}

// MoveStatus is what a venue says became of a move.
type MoveStatus string

// The statuses.
const (
	MoveDone    MoveStatus = "done"
	MovePending MoveStatus = "pending"
	MoveFailed  MoveStatus = "failed"
)

// MoveReceipt is a venue's answer about a move.
type MoveReceipt struct {
	VenueID string
	Status  MoveStatus
}

// TransferLimits are one user's caps on the moves of a coin, in that coin.
type TransferLimits struct {
	Coin                 string          `json:"coin"`
	PerTransfer          decimal.Decimal `json:"per_transfer"`
	PerDay               decimal.Decimal `json:"per_day"`
	PerDestinationPerDay decimal.Decimal `json:"per_destination_per_day"`
	InTransit            decimal.Decimal `json:"in_transit"`
	UpdatedAt            time.Time       `json:"updated_at"`
}

// TransferKey is a key that may move money, as it is stored: sealed, so that only
// wallet-manager can open it.
type TransferKey struct {
	ID         string
	UserID     string
	AccountID  string
	ExchangeID string
	VenueUID   string
	Title      string
	KeyHint    string // the last characters of the API key
	// Fingerprint is the SHA-256 of the API key, to know one that is stored
	// again as a trading key: the api cannot open Sealed.
	Fingerprint string
	Sealed      []byte
	Check       KeyCheck
	CreatedAt   time.Time
}

// SendEvent is one thing that happened to a move Gembo sends.
type SendEvent struct {
	ID     int64     `json:"id"`
	Step   int       `json:"step"` // 0 for the whole move
	Kind   string    `json:"kind"`
	Detail string    `json:"detail"`
	At     time.Time `json:"at"`
}

// The kinds of a SendEvent.
const (
	SendEventApproved  = "approved"
	SendEventClaimed   = "claimed"
	SendEventSent      = "sent"
	SendEventCredited  = "credited"
	SendEventFailed    = "failed"
	SendEventUnknown   = "unknown"
	SendEventStopped   = "stopped"
	SendEventResolved  = "resolved"
	SendEventDone      = "done"
	SendEventCancelled = "cancelled"
)

// Event adds an event of step n, 0 for the whole move.
func (s *Send) Event(at time.Time, n int, kind, detail string) {
	s.Events = append(s.Events, SendEvent{Step: n, Kind: kind, Detail: detail, At: at})
}
