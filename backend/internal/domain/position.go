package domain

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/shopspring/decimal"
)

// CloseNotSentNote starts the error message of a position whose close was not
// sent and that is therefore still held. position-manager writes it and the
// operator's command line reads it.
const CloseNotSentNote = "close not sent: "

// A size change or a margin transfer is asked for and made later, so one that
// does not go through is told on the position: its error message is what was
// asked for, then ChangeFailedNote or ChangeNotSentNote (the order guard refused
// it), then why. position-manager writes it and the operator's command line
// reads it, to tell the failure of its own request from any other message.
const (
	// SizeChangeNote takes the action and the base quantity.
	SizeChangeNote = "size %s of %s"
	// MarginTransferNote takes the amount and the leg.
	MarginTransferNote = "margin transfer of %s on the %s leg"

	ChangeFailedNote  = " failed: "
	ChangeNotSentNote = " not sent: "
	// ChangeUnknownNote is of a change that was sent and that the venue does not
	// show one way or the other.
	ChangeUnknownNote = " unknown: "
)

// PositionStatus represents the lifecycle state of a position.
type PositionStatus string

const (
	PositionStatusPending       PositionStatus = "pending"
	PositionStatusOpening       PositionStatus = "opening"
	PositionStatusOpen          PositionStatus = "open"
	PositionStatusPartiallyOpen PositionStatus = "partially_open"
	PositionStatusClosing       PositionStatus = "closing"
	PositionStatusClosed        PositionStatus = "closed"
	PositionStatusFailed        PositionStatus = "failed"
)

// CloseReason indicates why a position was closed.
type CloseReason string

const (
	CloseReasonNormal        CloseReason = "normal"         // closed via API request
	CloseReasonAutoClose     CloseReason = "auto_close"     // reactor detected one leg gone, closed other
	CloseReasonLiquidated    CloseReason = "liquidated"     // the venue liquidated or auto-deleveraged all of a leg (issue #221)
	CloseReasonTargetReached CloseReason = "target_reached" // spread converged to target (spread arb)
	CloseReasonStopLoss      CloseReason = "stop_loss"      // spread widened beyond stop-loss (spread arb)
	CloseReasonTimeout       CloseReason = "timeout"        // max hold duration exceeded (spread arb)
	CloseReasonExitRule      CloseReason = "exit_rule"      // an exit rule of a work order (issue #362)
	CloseReasonExitStopLoss  CloseReason = "exit_stop_loss" // the stop-loss of a work order's exit
	CloseReasonExitMaxHold   CloseReason = "exit_max_hold"  // the max hold of a work order's exit
	// CloseReasonLiquidationRisk is a pair closed before a venue took one of its
	// legs, for a position that opted in (issue #379).
	CloseReasonLiquidationRisk CloseReason = "liquidation_risk"
	CloseReasonFailed          CloseReason = "close_failed" // not closed: a close or a rollback did not complete, the position is still held
)

// ForcedClose is why a venue closed contracts by itself (issue #221). A trade or
// an order that the account sent has none.
type ForcedClose string

const (
	ForcedLiquidation ForcedClose = "liquidation" // the margin no longer covered the position
	ForcedADL         ForcedClose = "adl"         // auto-deleveraging: reduced to take on another account's liquidation
)

// LegLiquidation is a leg that the venue forced contracts off (issue #221). Both
// kinds are kept here; "liquidated" in a name means either.
type LegLiquidation struct {
	Leg  string      `json:"leg"` // "long" or "short"
	Kind ForcedClose `json:"kind"`
	At   time.Time   `json:"at"` // of the venue's last such trade seen
	// Whole is that it took the last of the leg. The position's close reason is
	// then "liquidated", whatever closes the other leg.
	Whole bool `json:"whole"`
}

// MergeLiquidations adds what has been learnt of the legs to what is known. A leg
// keeps its latest trade, and stays whole once it was.
func MergeLiquidations(have, add []LegLiquidation) []LegLiquidation {
	out := slices.Clone(have)
	for _, a := range add {
		i := slices.IndexFunc(out, func(l LegLiquidation) bool { return l.Leg == a.Leg })
		if i < 0 {
			out = append(out, a)
			continue
		}
		if a.At.After(out[i].At) {
			out[i].At, out[i].Kind = a.At, a.Kind
		}
		out[i].Whole = out[i].Whole || a.Whole
	}
	return out
}

// LiquidatedWhole reports whether the venue took all of a leg.
func LiquidatedWhole(legs []LegLiquidation) bool {
	return slices.ContainsFunc(legs, func(l LegLiquidation) bool { return l.Whole })
}

// SizeType indicates how the user specified the position size.
type SizeType string

const (
	SizeTypePrice    SizeType = "price"
	SizeTypeQuantity SizeType = "quantity"
)

// StopReason indicates why an open stopped before all of it was sent.
type StopReason string

const (
	StopReasonNone          StopReason = ""               // completed all steps
	StopReasonPriceExceeded StopReason = "price_exceeded" // bid/ask outside min/max range
	StopReasonDepth         StopReason = "depth"          // a book was over the max impact, or could not be used; not sent
	StopReasonStepFailed    StopReason = "step_failed"    // a portion order failed on one or both legs
	StopReasonOrderLimits   StopReason = "order_limits"   // a portion was below a venue minimum or off its amount step; not sent
	StopReasonOrderGuard    StopReason = "order_guard"    // the order guard refused a portion (mode, kill switch or a cap); not sent
	StopReasonConditions    StopReason = "conditions"     // an armed entry's offer or position feed no longer allowed a portion; not sent
)

// Position represents an open or historical arbitrage position consisting of
// a long leg on one exchange and a short leg on another. Supports both funding
// rate arbitrage and cross-exchange spread arbitrage.
type Position struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	// DealID is the deal of the position (issue #210).
	DealID        string          `json:"deal_id,omitempty"`
	Symbol        string          `json:"symbol"`
	Status        PositionStatus  `json:"status"`
	SizeType      SizeType        `json:"size_type"`
	RequestedSize decimal.Decimal `json:"requested_size"`
	// RequestedBaseQty is the canonical requested size in base asset units.
	// For size_type=quantity it equals requested_size. For size_type=price it is
	// resolved at open time using a reference price.
	RequestedBaseQty decimal.Decimal `json:"requested_base_qty"`

	// Arbitrage type: "funding" (default) or "spread".
	ArbitrageType ArbitrageType `json:"arbitrage_type"`

	// Spread arbitrage parameters (only used when ArbitrageType == "spread").
	//
	// TargetSpreadPct and StopLossSpreadPct are measured on the spread the
	// position can be closed at, ExitSpreadPct, not on the one it was opened at.
	// Zero means not set.
	EntrySpreadPct    decimal.Decimal `json:"entry_spread_pct"`     // spread % at position open time
	TargetSpreadPct   decimal.Decimal `json:"target_spread_pct"`    // close when the exit spread <= this (convergence target)
	StopLossSpreadPct decimal.Decimal `json:"stop_loss_spread_pct"` // close when the exit spread >= this (risk limit)
	MaxHoldDuration   int64           `json:"max_hold_duration"`    // max hold time in seconds; 0 = no limit

	// Stepped execution parameters (set at creation, immutable).
	PortionSize decimal.Decimal `json:"portion_size"` // size per step (same unit as SizeType); 0 = single-shot
	PriceMin    decimal.Decimal `json:"price_min"`    // min acceptable price; 0 = no lower bound
	PriceMax    decimal.Decimal `json:"price_max"`    // max acceptable price; 0 = no upper bound
	// MaxImpactPct is the most, in percent, that the average fill of an order may
	// be from the middle of its book, on either leg going in (issue #177). It is
	// checked against fresh books at create and before each open order; a close
	// is never held back by it. 0 = not checked.
	MaxImpactPct  decimal.Decimal `json:"max_impact_pct"`
	Leverage      int             `json:"leverage"`       // per-position leverage (1, 2, 3, etc.)
	MarginCapital decimal.Decimal `json:"margin_capital"` // declared available collateral in USD; 0 = unchecked

	// Stepped execution progress.
	StepsCompleted int        `json:"steps_completed"` // portions successfully filled
	StepsTotal     int        `json:"steps_total"`     // total planned portions (0 = single-shot)
	StopReason     StopReason `json:"stop_reason"`     // why execution stopped early; "" = normal

	// Long leg.
	LongExchangeID    string          `json:"long_exchange_id"`
	LongCredentialID  string          `json:"long_credential_id"`
	LongContractSize  decimal.Decimal `json:"long_contract_size"`
	LongEntryPrice    decimal.Decimal `json:"long_entry_price"`
	LongFilledQty     decimal.Decimal `json:"long_filled_qty"` // contracts
	LongFilledBaseQty decimal.Decimal `json:"long_filled_base_qty"`
	LongEntryCost     decimal.Decimal `json:"long_entry_cost"`
	LongEntryFees     decimal.Decimal `json:"long_entry_fees"`

	// Short leg.
	ShortExchangeID    string          `json:"short_exchange_id"`
	ShortCredentialID  string          `json:"short_credential_id"`
	ShortContractSize  decimal.Decimal `json:"short_contract_size"`
	ShortEntryPrice    decimal.Decimal `json:"short_entry_price"`
	ShortFilledQty     decimal.Decimal `json:"short_filled_qty"` // contracts
	ShortFilledBaseQty decimal.Decimal `json:"short_filled_base_qty"`
	ShortEntryCost     decimal.Decimal `json:"short_entry_cost"`
	ShortEntryFees     decimal.Decimal `json:"short_entry_fees"`

	// The impact of closing each leg that the books showed when its last open
	// order was sent: of all the leg would then hold, in percent. For display
	// only, and only with a max impact. Null when no book was read for it, or
	// the levels read could not fill it.
	LongExitImpactPct  decimal.NullDecimal `json:"long_exit_impact_pct"`
	ShortExitImpactPct decimal.NullDecimal `json:"short_exit_impact_pct"`

	// Close details (populated when position is closed).
	LongExitPrice  decimal.Decimal `json:"long_exit_price"`
	LongCloseFees  decimal.Decimal `json:"long_close_fees"`
	ShortExitPrice decimal.Decimal `json:"short_exit_price"`
	ShortCloseFees decimal.Decimal `json:"short_close_fees"`

	// Live state updated by the position reactor via collector events.
	LongMarkPrice      decimal.Decimal `json:"long_mark_price"`
	ShortMarkPrice     decimal.Decimal `json:"short_mark_price"`
	LongUnrealizedPnL  decimal.Decimal `json:"long_unrealized_pnl"`
	ShortUnrealizedPnL decimal.Decimal `json:"short_unrealized_pnl"`
	TotalFundingPnL    decimal.Decimal `json:"total_funding_pnl"`

	// Liquidation & margin state (per-leg, updated by position reactor).
	LongLiquidationPrice  decimal.Decimal `json:"long_liquidation_price"`
	ShortLiquidationPrice decimal.Decimal `json:"short_liquidation_price"`
	LongLeverage          decimal.Decimal `json:"long_leverage"`
	ShortLeverage         decimal.Decimal `json:"short_leverage"`
	LongMarginMode        string          `json:"long_margin_mode"`
	ShortMarginMode       string          `json:"short_margin_mode"`
	LongNotional          decimal.Decimal `json:"long_notional"`
	ShortNotional         decimal.Decimal `json:"short_notional"`

	// IM/MM per-leg (updated by position reactor from exchange position events).
	// All three amounts are in the coin their leg settles in.
	// InitialMargin is the collateral locked to open the position.
	// MaintenanceMargin is the minimum collateral required to avoid liquidation.
	// MarginRatio = MaintenanceMargin / Collateral — approaching 1.0 means near-liquidation.
	// Collateral is the actual isolated margin balance allocated to the position.
	LongInitialMargin      decimal.Decimal `json:"long_initial_margin"`
	LongMaintenanceMargin  decimal.Decimal `json:"long_maintenance_margin"`
	LongMarginRatio        decimal.Decimal `json:"long_margin_ratio"`
	LongCollateral         decimal.Decimal `json:"long_collateral"`
	ShortInitialMargin     decimal.Decimal `json:"short_initial_margin"`
	ShortMaintenanceMargin decimal.Decimal `json:"short_maintenance_margin"`
	ShortMarginRatio       decimal.Decimal `json:"short_margin_ratio"`
	ShortCollateral        decimal.Decimal `json:"short_collateral"`

	// ADL quantile per leg (1–5, or 0 if exchange does not provide it).
	LongAdlQuantile  int `json:"long_adl_quantile"`
	ShortAdlQuantile int `json:"short_adl_quantile"`

	// When each leg's margin figures were last read from its venue: by a read of
	// the position (the REST floor, reconciliation), or by a stream message that
	// states the liquidation price. Nil when they never were (issue #352).
	LongMarginReadAt  *time.Time `json:"long_margin_read_at,omitempty"`
	ShortMarginReadAt *time.Time `json:"short_margin_read_at,omitempty"`

	// LastFillAt is when a leg last grew in the records, set by the store on the
	// write that grew it (issue #362). Nil when none has.
	LastFillAt *time.Time `json:"-"`

	// Close metadata.
	CloseReason CloseReason `json:"close_reason,omitempty"`

	// Liquidations are the legs the venue forced contracts off (issue #221). Only
	// store.PositionStore.RecordLiquidation writes them: an update of the position
	// does not, so that no writer holding an older copy can drop them.
	Liquidations []LegLiquidation `json:"liquidations,omitempty"`

	// Error info (set on failure).
	ErrorMessage string `json:"error_message,omitempty"`

	// Timestamps.
	CreatedAt time.Time  `json:"created_at"`
	OpenedAt  *time.Time `json:"opened_at,omitempty"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// ExchangeOrder represents an individual order placed on an exchange
// as part of opening or closing a position leg.
type ExchangeOrder struct {
	ID              string `json:"id"`
	UserID          string `json:"user_id"`
	PositionID      string `json:"position_id"`
	ExchangeID      string `json:"exchange_id"`
	ExchangeOrderID string `json:"exchange_order_id"`
	// ClientOrderID is chosen before the order is sent, derived from the position,
	// leg, action and Step, and stored first (issue #67). It is how an order whose
	// call failed is asked for. Empty for an order that was never sent (dry_run)
	// and for records made before it existed.
	ClientOrderID string `json:"client_order_id,omitempty"`
	// Step counts the orders of one leg and action of one position, from 1.
	Step             int             `json:"step,omitempty"`
	Symbol           string          `json:"symbol"`
	Side             OrderSide       `json:"side"`          // Buy or Sell
	Leg              string          `json:"leg"`           // "long" or "short"
	Action           string          `json:"action"`        // "open" or "close"
	RequestedQty     decimal.Decimal `json:"requested_qty"` // contracts
	RequestedBaseQty decimal.Decimal `json:"requested_base_qty"`
	ContractSize     decimal.Decimal `json:"contract_size"`
	FilledQty        decimal.Decimal `json:"filled_qty"` // contracts
	FilledBaseQty    decimal.Decimal `json:"filled_base_qty"`
	AveragePrice     decimal.Decimal `json:"average_price"`
	Cost             decimal.Decimal `json:"cost"`
	FeeCost          decimal.Decimal `json:"fee_cost"`
	// QuotedPrice is the best price of the side an open order takes, and
	// PredictedPrice the average fill its size had in the book read right before
	// it was sent (issue #177). Null when no book was read: the position has no
	// max impact, or the order opens nothing.
	QuotedPrice    decimal.NullDecimal `json:"quoted_price"`
	PredictedPrice decimal.NullDecimal `json:"predicted_price"`
	// Status is "pending" (stored, not yet sent), "submitted", "unknown" (sent,
	// and the call failed with no answer to whether the venue has it), the venue's
	// own status once it has answered ("open", "closed" for filled, "canceled"...),
	// "failed" (the venue does not have it) or "dry_run" (never sent).
	Status      string          `json:"status"`
	RawResponse json.RawMessage `json:"raw_response,omitempty"`
	// Unapplied says that the order changes the size of an open position and
	// the position does not hold its fill yet (issue #362). Set when the order
	// is stored; cleared only by store.PositionStore.ApplyFills.
	Unapplied bool `json:"-"`
	// WorkOrderID and WorkChunk are the work order and its chunk that the order
	// is of, "" and 0 for any other (issue #362).
	WorkOrderID string    `json:"-"`
	WorkChunk   int       `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// FundingPayment represents a single funding fee payment received or paid
// while a position is open.
type FundingPayment struct {
	ID         string          `json:"id"`
	ExternalID string          `json:"external_id,omitempty"`
	UserID     string          `json:"user_id"`
	PositionID string          `json:"position_id"`
	ExchangeID string          `json:"exchange_id"`
	Leg        string          `json:"leg"` // "long" or "short"
	Symbol     string          `json:"symbol"`
	Rate       decimal.Decimal `json:"rate"`
	Payment    decimal.Decimal `json:"payment"` // positive = received, negative = paid
	FundedAt   time.Time       `json:"funded_at"`
	CreatedAt  time.Time       `json:"created_at"`
}

// PositionFilter controls which positions are returned by list queries.
type PositionFilter struct {
	UserID string
	Status []PositionStatus
	Symbol string
}

// PositionEventSourceStream marks an event made from a message of the venue's
// position stream, which states only what the venue puts in it: a figure it
// leaves at zero is not known to be zero.
const PositionEventSourceStream = "stream"

// PositionEventSourceReconcile is the Source of an event that position-manager
// made itself, from its own REST read of a venue at startup. The events that
// account-data-collector publishes are "stream" and "rest".
const PositionEventSourceReconcile = "reconcile"

// ExchangePositionEvent represents a position state update from an exchange,
// published by the collector via Redis pubsub. The trader subscribes and
// reacts to these events (update PG, detect closures, auto-close, rebalance).
type ExchangePositionEvent struct {
	UserID           string          `json:"user_id"`
	CredentialID     string          `json:"credential_id"`
	ExchangeID       string          `json:"exchange_id"`
	Symbol           string          `json:"symbol"`
	Side             PositionSide    `json:"side"` // Long, Short, or None when closed
	Contracts        decimal.Decimal `json:"contracts"`
	ContractSize     decimal.Decimal `json:"contract_size"`
	BaseQty          decimal.Decimal `json:"base_qty"`
	EntryPrice       decimal.Decimal `json:"entry_price"`
	MarkPrice        decimal.Decimal `json:"mark_price"`
	LiquidationPrice decimal.Decimal `json:"liquidation_price"`
	UnrealizedPnL    decimal.Decimal `json:"unrealized_pnl"`
	Leverage         decimal.Decimal `json:"leverage"`
	MarginMode       string          `json:"margin_mode"`
	Notional         decimal.Decimal `json:"notional"`

	// Margin health fields (may be zero if exchange does not provide them).
	InitialMargin     decimal.Decimal `json:"initial_margin"`
	MaintenanceMargin decimal.Decimal `json:"maintenance_margin"`
	MarginRatio       decimal.Decimal `json:"margin_ratio"`
	Collateral        decimal.Decimal `json:"collateral"`

	// ADL quantile (1–5, or 0 if exchange does not provide it).
	AdlQuantile int `json:"adl_quantile"`

	// Timestamp is when the collector read these positions, not when it published
	// them: a consumer that acts on an event judges how old it is by it (issue
	// #68). An event with no Timestamp is one of unknown age.
	Timestamp time.Time `json:"timestamp"`
	// Source says where they were read: "stream" for a WebSocket message, "rest"
	// for the REST read that backs the stream. Empty on an event from before
	// there was one.
	Source string `json:"source,omitempty"`
}

// ExchangeFundingPaymentEvent represents an exact funding payment transaction
// produced by the private collector and consumed by the trader.
type ExchangeFundingPaymentEvent struct {
	UserID       string          `json:"user_id"`
	CredentialID string          `json:"credential_id"`
	ExchangeID   string          `json:"exchange_id"`
	PaymentID    string          `json:"payment_id"`
	Symbol       string          `json:"symbol"`
	Amount       decimal.Decimal `json:"amount"`
	Currency     string          `json:"currency"`
	Timestamp    time.Time       `json:"timestamp"`
}
