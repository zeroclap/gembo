package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Automatic margin top-up (issue #377, phase 3 of #348): position-manager adds
// margin by itself to a leg that gets close to liquidation, within caps, for the
// positions whose user switched it on. The server's margin_topup path must be on
// as well, which is off by default.

// MarginTopUp is a position's opt-in.
type MarginTopUp struct {
	PositionID string
	UserID     string
	// TriggerPct is the distance to liquidation, in percent, under which a leg is
	// topped up, and TargetPct the one a top-up is meant to put it back to.
	TriggerPct decimal.Decimal
	TargetPct  decimal.Decimal
	// SetAt is when it was switched on or changed. A transfer that may or may not
	// have been made holds its leg back only when it was asked for after this.
	SetAt time.Time
}

// TopUpBlock is why a leg that needs margin is given none.
type TopUpBlock string

const (
	// TopUpOff is that the server sends no top-up: its mode is not live or the
	// margin_topup switch is off.
	TopUpOff TopUpBlock = "switched_off"
	// TopUpDryRun is that the guard would have sent it, were its mode live.
	TopUpDryRun TopUpBlock = "dry_run"
	// TopUpCapsNotSet is that a cap of top-ups is not set.
	TopUpCapsNotSet TopUpBlock = "caps_not_set"
	// TopUpNoBalance is that the account holds nothing over the reserve.
	TopUpNoBalance TopUpBlock = "no_free_balance"
	// TopUpLegCap and TopUpAccountCap are that today's cap of the leg or of the
	// account is spent.
	TopUpLegCap     TopUpBlock = "leg_cap"
	TopUpAccountCap TopUpBlock = "account_cap"
	// TopUpUnknownTransfer is that an earlier transfer on the leg may or may not
	// have been made, and nothing is added until the operator has looked.
	TopUpUnknownTransfer TopUpBlock = "unknown_transfer"
	// TopUpNoEstimate is that the venue's figures do not let the amount be worked
	// out.
	TopUpNoEstimate TopUpBlock = "no_estimate"
	// TopUpUnreadable is that the position or the balance could not be read, or
	// what was read does not say how far the leg is from liquidation.
	TopUpUnreadable TopUpBlock = "venue_unreadable"
	// TopUpRefused is that the order guard refused it for another reason.
	TopUpRefused TopUpBlock = "refused"
	// TopUpCrossMargin is that the leg is on cross margin, which takes none.
	TopUpCrossMargin TopUpBlock = "cross_margin"
)

// Words says why, for a message.
func (b TopUpBlock) Words() string {
	switch b {
	case TopUpOff:
		return "the server does not send automatic top-ups: its order guard is not live or the margin_topup switch is off"
	case TopUpDryRun:
		return "the order guard is in dry_run, so nothing is sent"
	case TopUpCapsNotSet:
		return "the server has no caps for automatic top-ups"
	case TopUpNoBalance:
		return "the account holds nothing free over the reserve"
	case TopUpLegCap:
		return "today's cap of automatic top-ups for this leg is spent"
	case TopUpAccountCap:
		return "today's cap of automatic top-ups for this account is spent"
	case TopUpUnknownTransfer:
		return "an earlier transfer on this leg may or may not have been made: check the venue"
	case TopUpNoEstimate:
		return "the venue's figures do not let the amount be worked out"
	case TopUpUnreadable:
		return "the venue's position or balance could not be read"
	case TopUpRefused:
		return "the order guard refused it"
	case TopUpCrossMargin:
		return "the leg is on cross margin, which takes no margin of its own"
	}
	return "the reason is not known"
}

// MarginTopUpState is what is remembered of one leg of a position that opted in,
// so that a thing is told once, also after a restart.
type MarginTopUpState struct {
	PositionID string
	UserID     string
	Leg        string // "long" or "short"
	// Reason is why the leg was given nothing the last time it needed margin,
	// empty when nothing stood in the way, and Since when it began.
	Reason TopUpBlock
	Since  *time.Time
	// Told are the reasons told of in this episode, so that one that comes and
	// goes is told once.
	Told []TopUpBlock
	// ClearSince is since when the leg has been over its trigger.
	ClearSince *time.Time
}

// MarginTopUpSettings are a position's opt-in as the API serves it.
type MarginTopUpSettings struct {
	PositionID string              `json:"position_id"`
	Enabled    bool                `json:"enabled"`
	TriggerPct decimal.NullDecimal `json:"trigger_pct"`
	TargetPct  decimal.NullDecimal `json:"target_pct"`
	SetAt      *time.Time          `json:"set_at,omitempty"`
	Legs       []MarginTopUpLeg    `json:"legs"`
}

// MarginTopUpLeg is what is said of one leg of the position.
type MarginTopUpLeg struct {
	Leg        string `json:"leg"`
	ExchangeID string `json:"exchange_id"`
	// Covered is that the leg takes margin of its own, so it can be topped up.
	Covered bool `json:"covered"`
	// Reason is why a leg is not covered, or why it was given nothing the last
	// time it needed margin, and Why says it in words.
	Reason TopUpBlock `json:"reason,omitempty"`
	Why    string     `json:"why,omitempty"`
}
