package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// WorkOrder is the entry and exit of one deal that position-manager carries out
// by rules (issue #362). It is one row a deal: it enters in chunks while an
// entry rule holds, and then exits by the exit rules. Between chunks the
// position is an ordinary hedged one.
type WorkOrder struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	DealID string `json:"deal_id"`
	// PositionID is empty until the first chunk made the position.
	PositionID string `json:"position_id,omitempty"`
	// The pair and the strategy are the deal's request's, and Request the whole
	// of it; the store fills them in when it reads an order.
	Symbol          string          `json:"symbol"`
	LongExchangeID  string          `json:"long_exchange_id"`
	ShortExchangeID string          `json:"short_exchange_id"`
	Strategy        ArbitrageType   `json:"strategy"`
	Request         json.RawMessage `json:"-"`
	Phase           WorkPhase       `json:"phase"`
	State           WorkState       `json:"state"`
	Entry           *EntryTerms     `json:"entry"`
	Exit            *ExitTerms      `json:"exit"`
	// Chunks counts the chunks claimed, of both phases.
	Chunks   int          `json:"chunks"`
	Progress WorkProgress `json:"progress"`
	Baseline WorkBaseline `json:"baseline"`
	// HoldReason is what last kept the order from sending though a rule held; a
	// chunk that is sent clears it. It is "" when nothing has.
	HoldReason string `json:"hold_reason,omitempty"`
	HoldDetail string `json:"hold_detail,omitempty"`
	// EntryEndReason is how the entry ended, once it has; EndReason how the
	// order did.
	EntryEndReason string     `json:"entry_end_reason,omitempty"`
	EndReason      string     `json:"end_reason,omitempty"`
	CreatedBy      Actor      `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	EndedAt        *time.Time `json:"ended_at"`
}

// WorkPhase is which of its two halves an order is in.
type WorkPhase string

// The phases.
const (
	WorkEntry WorkPhase = "entry"
	WorkExit  WorkPhase = "exit"
)

// WorkState is where an order is.
type WorkState string

// The states.
const (
	WorkWaiting WorkState = "waiting" // for its rules
	WorkSending WorkState = "sending" // a chunk is out
	WorkEnded   WorkState = "ended"
)

// The reasons a work order, or its entry, ends.
const (
	WorkComplete        = "complete"
	WorkCancelled       = "cancelled"
	WorkExpired         = "expired"
	WorkLegFailed       = "leg_failed"       // one leg of a chunk was not filled as the other was
	WorkUnknownOrder    = "unknown_order"    // an order's result is unknown
	WorkInterrupted     = "interrupted"      // position-manager stopped during a chunk
	WorkPositionReduced = "position_reduced" // the position holds less than the order filled
	WorkRemainderSmall  = "remainder_too_small"
	WorkFailed          = "failed"
	WorkKeptAtMaxHold   = "max_hold_keep" // the exit ends at max hold and leaves the position
)

// MaxHoldAction is what an exit does when the position has been held for
// MaxHoldMs.
type MaxHoldAction string

// The actions.
const (
	AtMaxHoldClose MaxHoldAction = "close" // close all that is held
	AtMaxHoldKeep  MaxHoldAction = "keep"  // stop the exit rules, keep the position
)

// DefaultConfirmFor is how long a rule must hold before a chunk is sent when
// the operator states no other time.
const DefaultConfirmFor = 5 * time.Second

// MaxConfirmFor is the longest that can be asked for.
const MaxConfirmFor = 10 * time.Minute

// EntryTerms are how an order enters. The total and its unit are the deal's
// request.
type EntryTerms struct {
	Rules []Rule `json:"rules"`
	// ChunkSize is in the unit of the request's size.
	ChunkSize    decimal.Decimal `json:"chunk_size"`
	ConfirmForMs int64           `json:"confirm_for_ms"`
	MaxImpactPct decimal.Decimal `json:"max_impact_pct"`
	ExpiresAt    time.Time       `json:"expires_at"`
}

// ExitTerms are how an order exits.
type ExitTerms struct {
	Rules []Rule `json:"rules"`
	// ChunkSize is in SizeType's unit; zero closes all at once for every rule.
	ChunkSize    decimal.Decimal `json:"chunk_size"`
	SizeType     SizeType        `json:"size_type"`
	ConfirmForMs int64           `json:"confirm_for_ms"`
	// StopLossSpreadPct closes all when the exit spread reaches it; zero is
	// none.
	StopLossSpreadPct decimal.Decimal `json:"stop_loss_spread_pct"`
	MaxHoldMs         int64           `json:"max_hold_ms"`
	AtMaxHold         MaxHoldAction   `json:"at_max_hold"`
}

// WorkProgress is what an order's chunks filled. The values are the average
// price times the base quantity of each chunk, summed, so that a value over the
// quantity is the average price of the whole.
type WorkProgress struct {
	// EntryDone is what the entry chunks filled, in the request's unit.
	EntryDone       decimal.Decimal `json:"entry_done"`
	EntryBaseQty    decimal.Decimal `json:"entry_base_qty"`
	EntryLongValue  decimal.Decimal `json:"entry_long_value"`
	EntryShortValue decimal.Decimal `json:"entry_short_value"`
	EntryChunks     int             `json:"entry_chunks"`
	ExitBaseQty     decimal.Decimal `json:"exit_base_qty"`
	ExitLongValue   decimal.Decimal `json:"exit_long_value"`
	ExitShortValue  decimal.Decimal `json:"exit_short_value"`
	ExitChunks      int             `json:"exit_chunks"`
	// EntryRule and ExitRule are the number, from 1, of the rule that sent the
	// last chunk; 0 before one did.
	EntryRule int `json:"entry_rule"`
	ExitRule  int `json:"exit_rule"`
	// ExitTrigger is what ended the exit: "rule", "stop_loss" or "max_hold".
	ExitTrigger   string     `json:"exit_trigger,omitempty"`
	FirstFillAt   *time.Time `json:"first_fill_at,omitempty"`
	EntryEndedAt  *time.Time `json:"entry_ended_at,omitempty"`
	ExitStartedAt *time.Time `json:"exit_started_at,omitempty"`
}

// EntrySpread is the spread the entry chunks filled at, null before any.
func (p WorkProgress) EntrySpread() decimal.NullDecimal {
	if !p.EntryBaseQty.IsPositive() {
		return decimal.NullDecimal{}
	}
	return SpreadInOf(p.EntryLongValue.Div(p.EntryBaseQty), p.EntryShortValue.Div(p.EntryBaseQty))
}

// ExitSpread is the spread the exit chunks filled at, null before any.
func (p WorkProgress) ExitSpread() decimal.NullDecimal {
	if !p.ExitBaseQty.IsPositive() {
		return decimal.NullDecimal{}
	}
	return ExitSpreadOf(p.ExitLongValue.Div(p.ExitBaseQty), p.ExitShortValue.Div(p.ExitBaseQty))
}

// WorkBaseline is what the market was when the order was accepted, and at its
// ends, to judge afterwards whether waiting paid. A figure that was not read is
// null.
type WorkBaseline struct {
	// EntrySpread is at the books' prices for the whole size when accepted.
	EntrySpread      decimal.NullDecimal `json:"entry_spread"`
	ExitSpread       decimal.NullDecimal `json:"exit_spread"`
	FundingAPR       decimal.NullDecimal `json:"funding_apr"`
	FundingAPRAtFill decimal.NullDecimal `json:"funding_apr_at_first_fill"`
	FundingAPRAtEnd  decimal.NullDecimal `json:"funding_apr_at_end"`
}
