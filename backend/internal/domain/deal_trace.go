package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Reading deals (issues #211 and #212, design in #205). A DealTrace is one deal
// assembled into its phases, a DealSummary its row in a list; internal/pkg/dealtrace
// makes both and has the rules. Whatever is not known is null, and is said.

// DealRecord is what is stored of one deal, read at one instant. A list or a
// report reads only some of it: no orders, and a P&L without its entries.
type DealRecord struct {
	Deal   Deal
	Events []DealEvent
	// Position is the position of the deal, nil once it was deleted.
	Position *Position
	Orders   []ExchangeOrder
	// PnL is the stored P&L of the position, nil when none is stored.
	PnL *PositionPnL
	// WorkOrders are the deal's work orders, oldest first, none when it never
	// had one (issue #362). There is more than one when exit rules were given
	// after an order had ended.
	WorkOrders []WorkOrder
}

// DealFilter selects deals to read. A zero field does not filter.
type DealFilter struct {
	States   []DealState
	Strategy ArbitrageType
	// From and Before bound when the deal was created: from From, and before
	// Before.
	From, Before time.Time
	// EventKinds are the events to read with each deal; none when empty.
	EventKinds []DealEventKind
}

// DealTrace is one deal and what is known of each of its phases, as
// GET /v1/deals/{id} serves it.
type DealTrace struct {
	Deal   Deal        `json:"deal"`
	Events []DealEvent `json:"events"`
	Offer  TraceOffer  `json:"offer"`
	Entry  TraceEntry  `json:"entry"`
	Held   TraceHeld   `json:"held"`
	// Funding is null for a spread deal and for a refused one.
	Funding *TraceFunding `json:"funding"`
	Exit    TraceExit     `json:"exit"`
	Result  TraceResult   `json:"result"`
	// Rules is how the deal's rules entered and exited it, null for a deal
	// with no work order.
	Rules *TraceRules `json:"rules"`
	// Orders names the orders of the position; the venue facts of each are at
	// GET /v1/positions/{id}/orders and /pnl.
	Orders []TraceOrder `json:"orders"`
	// Gaps says what a phase is missing, and why.
	Gaps []TraceGap `json:"gaps"`
}

// TracePhase is a part of a DealTrace.
type TracePhase string

// The phases of a DealTrace.
const (
	PhaseOffer   TracePhase = "offer"
	PhaseEntry   TracePhase = "entry"
	PhaseHeld    TracePhase = "held"
	PhaseFunding TracePhase = "funding"
	PhaseExit    TracePhase = "exit"
	PhaseResult  TracePhase = "result"
	PhaseRules   TracePhase = "rules"
)

// TraceGap is something a phase does not say, and why.
type TraceGap struct {
	Phase  TracePhase `json:"phase"`
	Reason string     `json:"reason"`
}

// TraceOffer is the offer the deal was opened on.
type TraceOffer struct {
	// Typed is false for a deal from before offers were typed: nothing is
	// compared with its offer.
	Typed   bool         `json:"typed"`
	Absent  OfferAbsence `json:"absent,omitempty"`
	Version string       `json:"version,omitempty"`
	ReadAt  time.Time    `json:"read_at,omitzero"`
	// AgeMs is how old the older quote was when the API read the offer.
	AgeMs *int64 `json:"age_ms"`
	// The net APR after fees of a funding offer, or the net spread of a spread
	// one, and what could be traded at its quoted prices going in.
	NetAPRPct    decimal.NullDecimal `json:"net_apr_pct"`
	NetSpreadPct decimal.NullDecimal `json:"net_spread_pct"`
	EntryTopUSD  decimal.NullDecimal `json:"entry_top_usd"`
	// What the client showed, when that was another version.
	ShownVersion     string      `json:"shown_version,omitempty"`
	ShownRecommended *bool       `json:"shown_recommended"`
	Drift            *OfferDrift `json:"drift"`
	Bounds           *DealBounds `json:"bounds"`
}

// TraceEntry is how the position was opened.
type TraceEntry struct {
	StepsTotal int            `json:"steps_total"` // 0 = one order per leg
	Steps      []StepEvent    `json:"steps"`
	NotSent    []NotSentEvent `json:"not_sent"`
	OpenedAt   *time.Time     `json:"opened_at"`
	// Status is what it opened as: open or partially_open.
	Status PositionStatus `json:"status,omitempty"`
	// The spread the offer showed beside the one the opening fills gave.
	ExpectedSpreadPct decimal.NullDecimal `json:"expected_spread_pct"`
	FilledSpreadPct   decimal.NullDecimal `json:"filled_spread_pct"`
	// Each leg's opening fills against the offer's quote; null when not known.
	Long  *TraceLeg `json:"long"`
	Short *TraceLeg `json:"short"`
	// Predicted is what the books said right before the open orders.
	Predicted *FillPrediction `json:"predicted"`
}

// TraceLeg is one leg's average opening fill against the offer's quote of it.
// SlippageBp is in basis points; positive is worse than the quote.
type TraceLeg struct {
	Venue       string          `json:"venue"`
	QuotedPrice decimal.Decimal `json:"quoted_price"`
	FilledPrice decimal.Decimal `json:"filled_price"`
	BaseQty     decimal.Decimal `json:"base_qty"`
	SlippageBp  decimal.Decimal `json:"slippage_bp"`
}

// TraceHeld is what happened while the position was held.
type TraceHeld struct {
	// HoldSecs is from opening to closing; null while it is held.
	HoldSecs    *int64            `json:"hold_secs"`
	FeedHolds   []TraceFeedHold   `json:"feed_holds"`
	Margin      []MarginEvent     `json:"margin"`       // transfers made and failed
	SizeChanges []SizeEvent       `json:"size_changes"` // made and failed
	Rebalances  []RebalancedEvent `json:"rebalances"`
}

// TraceFeedHold is how often an automatic order was held for the feed of one
// account, and for how long in all.
type TraceFeedHold struct {
	Path  string `json:"path"`
	Venue string `json:"venue"`
	Holds int    `json:"holds"`
	// HeldSecs adds up the holds that were released. StillHeld is true when the
	// last one was not: it is not in HeldSecs.
	HeldSecs  int64 `json:"held_secs"`
	StillHeld bool  `json:"still_held"`
}

// TraceFunding is what a funding deal was offered to be paid, and was paid.
type TraceFunding struct {
	// Expected is the offer's rates held constant at each settlement the
	// position was held over; so far, while it is held.
	Expected    decimal.NullDecimal `json:"expected"`
	Settlements int                 `json:"settlements"` // expected, both legs
	// Paid is what the stored P&L adds up, and Payments how many it holds.
	Paid     decimal.NullDecimal `json:"paid"`
	Payments int                 `json:"payments"`
	// Paid7dBaseline is what the pair had paid in the 7 days before the offer,
	// held over the same settlements. Null when the offer's history does not
	// cover them (Paid7dMissing) or says nothing (Paid7dNote).
	Paid7dBaseline decimal.NullDecimal `json:"paid_7d_baseline"`
	Paid7dMissing  []FundingMissing    `json:"paid_7d_missing"`
	Paid7dNote     string              `json:"paid_7d_note,omitempty"`
}

// TraceExit is how the position was closed.
type TraceExit struct {
	CloseReason CloseReason `json:"close_reason,omitempty"`
	// Who asked for the last close, and when; null when no close was asked for
	// or the deal does not say.
	RequestedBy *Actor       `json:"requested_by"`
	RequestedAt *time.Time   `json:"requested_at"`
	Trigger     *ExitTrigger `json:"trigger"`
	// Where the exit snapshot was taken from, and what it saw.
	SnapshotSource    string              `json:"snapshot_source,omitempty"`
	SnapshotAt        *time.Time          `json:"snapshot_at"`
	SnapshotSpreadPct decimal.NullDecimal `json:"snapshot_spread_pct"`
	// FilledSpreadPct is the exit spread the closing fills gave, and QualityPct
	// that less the snapshot's, in percentage points: positive cost more than
	// the quotes showed.
	FilledSpreadPct decimal.NullDecimal `json:"filled_spread_pct"`
	QualityPct      decimal.NullDecimal `json:"quality_pct"`
	// Failures are the closes that were not sent or did not complete.
	Failures []string `json:"failures"`
}

// TraceResult is what the deal came to.
type TraceResult struct {
	ClosedAt *time.Time `json:"closed_at"`
	// Complete is true when a stored P&L holds everything it should; Issues says
	// what one lacks.
	Complete bool     `json:"complete"`
	Issues   []string `json:"issues"`
	Currency string   `json:"currency,omitempty"`
	// Net is the stored net P&L; null when none is stored.
	Net decimal.NullDecimal `json:"net"`
	// ExpectedNet is what the offer promised for what was filled, and
	// EdgeCaptured the net over that, as a ratio (0.62 is 62 %). NoEdge says why
	// there is no EdgeCaptured.
	ExpectedNet  decimal.NullDecimal `json:"expected_net"`
	EdgeCaptured decimal.NullDecimal `json:"edge_captured"`
	NoEdge       *DealNoEdge         `json:"no_edge"`
}

// Why a deal has no edge captured, and so is left out of those figures.
const (
	NoEdgeRefused             = "refused" // a check stopped the open (issue #215)
	NoEdgeNeverOpened         = "never_opened"
	NoEdgeNotClosed           = "not_closed"
	NoEdgePnLIncomplete       = "pnl_incomplete"
	NoEdgeLegacyUntyped       = "legacy_untyped"
	NoEdgeNoExpected          = "no_expected"
	NoEdgeExpectedNotPositive = "expected_not_positive"
)

// DealNoEdge is why a deal has no edge captured: one of the NoEdge constants,
// and what about it.
type DealNoEdge struct {
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// TraceRules is how a deal that ran by rules (issue #362) was entered and
// exited.
type TraceRules struct {
	WorkOrderID string    `json:"work_order_id"`
	Phase       WorkPhase `json:"phase"`
	State       WorkState `json:"state"`
	// EndReason is how the order ended and EntryEndReason how its entry did,
	// empty while they run.
	EndReason      string `json:"end_reason,omitempty"`
	EntryEndReason string `json:"entry_end_reason,omitempty"`
	// Chunks counts the chunks sent, of both sides.
	Chunks int `json:"chunks"`
	// WaitedSecs is from when the order was accepted to its first fill, and
	// LastedSecs to when it ended.
	WaitedSecs *int64 `json:"waited_secs"`
	LastedSecs *int64 `json:"lasted_secs"`
	// FundingReceived is the funding of the stored P&L: received less paid.
	FundingReceived decimal.NullDecimal `json:"funding_received"`
	// The pair's funding APR when the order was accepted, at its first fill and
	// when it ended.
	FundingAPRAtArm       decimal.NullDecimal `json:"funding_apr_at_arm"`
	FundingAPRAtFirstFill decimal.NullDecimal `json:"funding_apr_at_first_fill"`
	FundingAPRAtEnd       decimal.NullDecimal `json:"funding_apr_at_end"`
	// Entry and Exit are each side, null for a side with no rules and no fill.
	Entry *TraceRuleSide `json:"entry"`
	Exit  *TraceRuleSide `json:"exit"`
}

// TraceRuleSide is one side of a deal's rules: the entry or the exit.
type TraceRuleSide struct {
	// Rules are the side's rules as an operator writes them, and Rule the
	// number, from 1, of the one that sent the last chunk; 0 before one did.
	Rules []string `json:"rules"`
	Rule  int      `json:"rule"`
	// Trigger is what ended an exit: "rule", "stop_loss" or "max_hold".
	Trigger string `json:"trigger,omitempty"`
	Chunks  int    `json:"chunks"`
	// BaseQty is what the side's chunks filled, in base units.
	BaseQty decimal.Decimal `json:"base_qty"`
	// SpreadPct is the spread the side's chunks filled at, and SpreadAtArmPct
	// the same at the books' prices for the whole size when the order was
	// accepted, both as the rules measure it.
	SpreadPct      decimal.NullDecimal `json:"spread_pct"`
	SpreadAtArmPct decimal.NullDecimal `json:"spread_at_arm_pct"`
}

// TraceOrder names an order of the position.
type TraceOrder struct {
	ClientOrderID string `json:"client_order_id,omitempty"`
	ExchangeID    string `json:"exchange_id"`
	Leg           string `json:"leg"`
	Action        string `json:"action"`
	Step          int    `json:"step,omitempty"`
	Status        string `json:"status"`
}

// DealSummary is a deal's row in GET /v1/deals.
type DealSummary struct {
	ID              string        `json:"id"`
	PositionID      string        `json:"position_id,omitempty"` // empty once deleted
	OpportunityKey  string        `json:"opportunity_key"`
	Symbol          string        `json:"symbol"`
	LongExchangeID  string        `json:"long_exchange_id"`
	ShortExchangeID string        `json:"short_exchange_id"`
	Strategy        ArbitrageType `json:"strategy"`
	Origin          string        `json:"origin"`
	State           DealState     `json:"state"`
	CreatedAt       time.Time     `json:"created_at"`
	ExpiresAt       *time.Time    `json:"expires_at,omitempty"` // of a deal that was armed
	EndedAt         *time.Time    `json:"ended_at"`
	EndReason       string        `json:"end_reason,omitempty"`
	// The offer's, as in TraceOffer.
	NetAPRPct    decimal.NullDecimal `json:"net_apr_pct"`
	NetSpreadPct decimal.NullDecimal `json:"net_spread_pct"`
	// The result's, as in TraceResult.
	Currency     string              `json:"currency,omitempty"`
	Net          decimal.NullDecimal `json:"net"`
	Complete     bool                `json:"complete"`
	ExpectedNet  decimal.NullDecimal `json:"expected_net"`
	EdgeCaptured decimal.NullDecimal `json:"edge_captured"`
	NoEdge       *DealNoEdge         `json:"no_edge"`
}
