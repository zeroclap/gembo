package domain

import (
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// A margin transfer is one top-up of a leg's isolated margin (issue #352). It is
// stored before anything is sent, sent once, and then looked for at the venue:
// what the call answered is not taken for what the venue did.

// MarginTransferState is how far a margin transfer got.
type MarginTransferState string

const (
	MarginTransferRequested MarginTransferState = "requested" // stored, nothing sent
	MarginTransferSending   MarginTransferState = "sending"   // being sent, or sent and not yet looked for
	MarginTransferDone      MarginTransferState = "done"      // the venue shows the margin on the leg
	MarginTransferFailed    MarginTransferState = "failed"    // the venue was not changed
	MarginTransferUnknown   MarginTransferState = "unknown"   // sent, and the venue does not show whether it was made
)

// InFlight says that the transfer has not ended: no other is taken for its leg.
func (s MarginTransferState) InFlight() bool {
	return s == MarginTransferRequested || s == MarginTransferSending
}

// MarginSource is who asked for a transfer.
type MarginSource string

const (
	MarginByOperator  MarginSource = "operator" // someone asked for it
	MarginByAutoTopUp MarginSource = "auto"     // position-manager, by the position's opt-in (issue #377)
)

// MarginNotSentPrefix begins the error of a transfer that never left Gembo.
const MarginNotSentPrefix = "not sent: "

// MarginFigures is what a venue stated of a leg when it was read for a transfer.
// A figure the venue does not state is 0.
type MarginFigures struct {
	Contracts        decimal.Decimal `json:"contracts"`
	Collateral       decimal.Decimal `json:"collateral"`
	UnrealizedPnL    decimal.Decimal `json:"unrealized_pnl"`
	LiquidationPrice decimal.Decimal `json:"liquidation_price"`
	MarkPrice        decimal.Decimal `json:"mark_price"`
	ReadAt           time.Time       `json:"read_at"`
}

// MarginTransfer is one top-up of one leg of a position. Amount is in Coin and
// always positive: margin is only added.
type MarginTransfer struct {
	ID           string              `json:"id"`
	UserID       string              `json:"user_id"`
	PositionID   string              `json:"position_id"`
	Leg          string              `json:"leg"` // "long" or "short"
	ExchangeID   string              `json:"exchange_id"`
	CredentialID string              `json:"credential_id"`
	Coin         string              `json:"coin"`
	Amount       decimal.Decimal     `json:"amount"`
	State        MarginTransferState `json:"state"`
	Source       MarginSource        `json:"source"`
	// Error is why it failed or is unknown; one that begins with
	// MarginNotSentPrefix never left Gembo.
	Error       string         `json:"error,omitempty"`
	RequestedAt time.Time      `json:"requested_at"`
	SentAt      *time.Time     `json:"sent_at,omitempty"`
	FinishedAt  *time.Time     `json:"finished_at,omitempty"`
	Before      *MarginFigures `json:"before,omitempty"`
	After       *MarginFigures `json:"after,omitempty"`
}

// GuardRefusedText is in every note of something the order guard refused.
const GuardRefusedText = "order guard refused"

// MarginNoteCleared says whether a margin transfer that was made on leg makes
// the position's error message stale: one of an earlier transfer on that leg, or
// of anything the order guard refused.
func MarginNoteCleared(current, leg string) bool {
	rest, ok := strings.CutPrefix(current, "margin transfer of ")
	return ok && strings.Contains(rest, " on the "+leg+" leg ") || strings.Contains(current, GuardRefusedText)
}

// UnresolvedTransfer is the leg's transfer that may or may not have been made,
// when nothing that was made has been asked for since: the newest that did not
// fail. transfers are the position's, newest first.
func UnresolvedTransfer(transfers []MarginTransfer, leg string) *MarginTransfer {
	for i := range transfers {
		t := &transfers[i]
		if t.Leg != leg || t.State == MarginTransferFailed {
			continue
		}
		if t.State == MarginTransferUnknown {
			return t
		}
		return nil
	}
	return nil
}

// Note is what an ended transfer leaves as its position's error message: what
// went wrong, or "" when it was made.
func (t MarginTransfer) Note() string {
	what := fmt.Sprintf(MarginTransferNote, t.Amount, t.Leg)
	switch t.State {
	case MarginTransferFailed:
		if why, ok := strings.CutPrefix(t.Error, MarginNotSentPrefix); ok {
			return what + ChangeNotSentNote + why
		}
		return what + ChangeFailedNote + t.Error
	case MarginTransferUnknown:
		return what + ChangeUnknownNote + t.Error
	}
	return ""
}
