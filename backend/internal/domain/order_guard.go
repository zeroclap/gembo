package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// KillSwitch is the persisted halt of the order guard (issue #66). While it is
// on, nothing that opens or increases exposure is sent.
type KillSwitch struct {
	Halted bool      `json:"halted"`
	Reason string    `json:"reason,omitempty"`
	Since  time.Time `json:"since,omitzero"`
}

// RealizedPnL is the price P&L of one reduce-only fill. The day's sum is what
// the daily realized loss cap is judged on.
type RealizedPnL struct {
	PositionID string
	ExchangeID string
	Leg        string // "long" or "short"
	PnL        decimal.Decimal
	At         time.Time
}

// Actions of a PositionSizeSignal.
const (
	SizeActionIncrease = "increase"
	SizeActionReduce   = "reduce"
)

// PositionSizeSignal asks position-manager, the only process that sends orders,
// to change an open position's size on both legs.
type PositionSizeSignal struct {
	PositionID   string          `json:"position_id"`
	Action       string          `json:"action"` // SizeActionIncrease or SizeActionReduce
	DeltaBaseQty decimal.Decimal `json:"delta_base_qty"`
}

// PositionMarginSignal asks position-manager to move isolated margin on one leg.
// A positive amount adds margin.
type PositionMarginSignal struct {
	PositionID string          `json:"position_id"`
	Leg        string          `json:"leg"` // "long" or "short"
	Amount     decimal.Decimal `json:"amount"`
}
