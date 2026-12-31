package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Closing in time (issue #379, phase 4 of #348): position-manager closes both
// legs of a position by itself before a venue takes one of them, for the
// positions whose user switched it on. The server's margin_close path must be on
// as well, which is off by default. It is apart from the automatic top-up, so
// that a position can have either or both.

// MarginClose is a position's opt-in.
type MarginClose struct {
	PositionID string
	UserID     string
	// ClosePct is the distance to liquidation, in percent, at or under which the
	// position is closed.
	ClosePct decimal.Decimal
	// SetAt is when it was switched on or changed.
	SetAt time.Time
}

// CloseBlock is why a position that is due to be closed is not.
type CloseBlock string

const (
	// CloseBlockOff is that the server sends no such close: its mode is not live
	// or the margin_close switch is off.
	CloseBlockOff CloseBlock = "switched_off"
	// CloseBlockDryRun is that the guard would have sent it, were its mode live.
	CloseBlockDryRun CloseBlock = "dry_run"
	// CloseBlockUnreadable is that a leg could not be read at its venue, so
	// neither is closed.
	CloseBlockUnreadable CloseBlock = "venue_unreadable"
	// CloseBlockOneLeg is that the position does not hold both legs, and one leg
	// is never closed alone.
	CloseBlockOneLeg CloseBlock = "one_leg"
	// CloseBlockCloseFailed is that an earlier close did not complete, so it is
	// not sent again by itself.
	CloseBlockCloseFailed CloseBlock = "close_failed"
	// CloseBlockRefused is that the order guard refused it for another reason.
	CloseBlockRefused CloseBlock = "refused"
)

// Words says why, for a message.
func (b CloseBlock) Words() string {
	switch b {
	case CloseBlockOff:
		return "the server does not close by itself: its order guard is not live or the margin_close switch is off"
	case CloseBlockDryRun:
		return "the order guard is in dry_run, so nothing is sent"
	case CloseBlockUnreadable:
		return "a leg could not be read at its venue, so neither leg is closed"
	case CloseBlockOneLeg:
		return "the position does not hold both legs, and one leg is never closed alone"
	case CloseBlockCloseFailed:
		return "an earlier close did not complete, so it is not sent again by itself"
	case CloseBlockRefused:
		return "the order guard refused it"
	}
	return "the reason is not known"
}

// MarginCloseState is what is remembered of one leg of a position that opted in,
// so that why it was not closed is told once, also after a restart.
type MarginCloseState struct {
	PositionID string
	UserID     string
	Leg        string // "long" or "short"
	// Reason is why the position was not closed the last time the leg was due,
	// empty when nothing stood in the way, and Since when it began.
	Reason CloseBlock
	Since  *time.Time
	// Told are the reasons told of in this episode.
	Told []CloseBlock
	// ClearSince is since when the leg has been over the level.
	ClearSince *time.Time
}

// MarginCloseSettings are a position's opt-in as the API serves it.
type MarginCloseSettings struct {
	PositionID string              `json:"position_id"`
	Enabled    bool                `json:"enabled"`
	ClosePct   decimal.NullDecimal `json:"close_pct"`
	SetAt      *time.Time          `json:"set_at,omitempty"`
}
