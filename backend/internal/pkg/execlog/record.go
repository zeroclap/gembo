// Package execlog is the execution log (issue #362): a record of every decision
// an entry or exit order made, so that a job can later tell what worked with
// nobody measuring by hand. It is not the system of record. Orders, fills and
// the deal's timeline stay in Postgres; this says why they came to be.
//
// The rules, which every later feature that decides to trade follows:
//
//   - Joinable: every record names the deal, position, work order, chunk, venues
//     and symbol, and an order's record its client order ID.
//   - Stable: the field names below and SchemaVersion are a contract. Amounts
//     are decimal strings, a figure that is not known is null, times are UTC.
//     TestSchemaIsPinned fails on a field added, removed or renamed; a change of
//     meaning bumps the version.
//   - Bounded: a record is written on a change, plus one summary a period while
//     an order waits, never one for each quote.
//   - Safe: no key, balance, account or credential, and no error text of a
//     venue: a code of ours says why.
//   - Kept: a file of its own, a day to a file, on a volume that Docker's log
//     rotation does not reach, removed after Keep.
package execlog

import (
	"time"

	"github.com/shopspring/decimal"
)

// SchemaVersion is the version of the records below. 2 added the margin_close
// record; a record of version 1 reads as it did.
const SchemaVersion = 2

// Kind says what a record is of.
type Kind string

const (
	// KindRule is a rule, or one condition of it, beginning or ceasing to be met.
	KindRule Kind = "rule"
	// KindChunk is a chunk decided on: sent, or held with the reason.
	KindChunk Kind = "chunk"
	// KindOrder is a venue order: sent, and then what became of it.
	KindOrder Kind = "order"
	// KindHold is a work order held, or released.
	KindHold Kind = "hold"
	// KindEnd is a work order ending, with a summary.
	KindEnd Kind = "end"
	// KindSummary is what a waiting work order has seen since the last one.
	KindSummary Kind = "summary"
	// KindMarginClose is a close of a pair decided on for liquidation risk (issue
	// #379): asked for, or not with the reason. It is of no work order.
	KindMarginClose Kind = "margin_close"
)

// Sides of a work order.
const (
	SideEntry = "entry"
	SideExit  = "exit"
)

// Record is one line of the log. Exactly one of the payloads is set, the one
// Kind names.
type Record struct {
	V    int       `json:"v"`
	At   time.Time `json:"at"`
	Kind Kind      `json:"kind"`
	// Side is "entry" or "exit".
	Side   string `json:"side"`
	DealID string `json:"deal_id"`
	// PositionID is empty before the first chunk made the position.
	PositionID string `json:"position_id"`
	// OrderID is the work order: the entry or exit the operator asked for.
	OrderID string `json:"order_id"`
	// Chunk counts from 1; 0 on a record that is of no chunk.
	Chunk         int    `json:"chunk"`
	Symbol        string `json:"symbol"`
	LongExchange  string `json:"long_exchange"`
	ShortExchange string `json:"short_exchange"`
	// Venue and ClientOrderID are of an order record only.
	Venue         string `json:"venue"`
	ClientOrderID string `json:"client_order_id"`
	// Mode is the order guard's mode: in dry_run decisions are made and logged,
	// and nothing is sent.
	Mode string `json:"mode"`

	Rule    *Rule    `json:"rule,omitempty"`
	Decided *Chunk   `json:"decided,omitempty"`
	Order   *Order   `json:"order,omitempty"`
	Hold    *Hold    `json:"hold,omitempty"`
	End     *End     `json:"end,omitempty"`
	Waiting *Summary `json:"waiting,omitempty"`

	MarginClose *MarginClose `json:"margin_close,omitempty"`
}

// MarginClose is a decision to close a position before a venue takes a leg.
type MarginClose struct {
	// Leg is the one at its level.
	Leg string `json:"leg"`
	// Send is true when the close was asked for, and Reason why it was not.
	Send   bool   `json:"send"`
	Reason string `json:"reason"`
	// DistancePct is how far the leg was from liquidation and LevelPct the
	// position's level.
	DistancePct decimal.NullDecimal `json:"distance_pct"`
	LevelPct    decimal.Decimal     `json:"level_pct"`
	// What was read of the leg at ReadAt, null on a record of a close that was
	// not asked for.
	MarkPrice        decimal.NullDecimal `json:"mark_price"`
	Quote            decimal.NullDecimal `json:"quote"`
	LiquidationPrice decimal.NullDecimal `json:"liquidation_price"`
	ReadAt           *time.Time          `json:"read_at"`
}

// Rule is a change of whether a rule is met. Condition is the index of one
// condition in the rule, or -1 for the rule as a whole.
type Rule struct {
	Rule      int    `json:"rule"`
	Condition int    `json:"condition"`
	Text      string `json:"text"`
	Met       bool   `json:"met"`
	// Value is the figure at the change; null for a whole rule.
	Value decimal.NullDecimal `json:"value"`
	// Best is the figure's best value while it was met, and MetForMs how long
	// that was: of a record that says it stopped.
	Best     decimal.NullDecimal `json:"best"`
	MetForMs int64               `json:"met_for_ms"`
	// Flips counts the changes since the last record of this one that were too
	// close together to write.
	Flips int `json:"flips"`
}

// Condition is one condition as it was judged.
type Condition struct {
	Rule      int             `json:"rule"`
	Condition int             `json:"condition"`
	Figure    string          `json:"figure"`
	Op        string          `json:"op"`
	Limit     decimal.Decimal `json:"limit"`
	// Value is what was read, null when it is not known, and Unknown says why.
	Value   decimal.NullDecimal `json:"value"`
	Unknown string              `json:"unknown"`
	Met     bool                `json:"met"`
}

// Leg is what was known of one leg when a chunk was decided.
type Leg struct {
	Bid     decimal.NullDecimal `json:"bid"`
	Ask     decimal.NullDecimal `json:"ask"`
	QuoteAt *time.Time          `json:"quote_at"`
	// FundingRate is the fraction for one interval.
	FundingRate          decimal.NullDecimal `json:"funding_rate"`
	FundingIntervalHours int                 `json:"funding_interval_hours"`
	FundingAt            *time.Time          `json:"funding_at"`
	NextFundingAt        *time.Time          `json:"next_funding_at"`
	// BookIn and BookOut are the average fill of the chunk going in and coming
	// out, in the book read for the decision.
	BookIn  decimal.NullDecimal `json:"book_in"`
	BookOut decimal.NullDecimal `json:"book_out"`
	BookAt  *time.Time          `json:"book_at"`
}

// Chunk is a decision on one chunk.
type Chunk struct {
	// Send is true when the chunk was handed to the venues.
	Send bool `json:"send"`
	// Reason is why it was not: a code.
	Reason     string          `json:"reason"`
	BaseQty    decimal.Decimal `json:"base_qty"`
	Conditions []Condition     `json:"conditions"`
	Long       Leg             `json:"long"`
	Short      Leg             `json:"short"`
}

// Stages of an order record.
const (
	StageSent = "sent"
	StageDone = "done"
)

// Outcomes of an order.
const (
	OutcomeFilled   = "filled"
	OutcomeRejected = "rejected"
	OutcomeUnknown  = "unknown"
	OutcomeNotSent  = "not_sent"
)

// Order is one venue order. The "sent" record is written when it is handed to
// the venue and the "done" one when its result is known, or not.
type Order struct {
	Stage      string          `json:"stage"`
	Outcome    string          `json:"outcome"`
	Leg        string          `json:"leg"`
	Side       string          `json:"side"`
	ReduceOnly bool            `json:"reduce_only"`
	Contracts  decimal.Decimal `json:"contracts"`
	BaseQty    decimal.Decimal `json:"base_qty"`
	FilledBase decimal.Decimal `json:"filled_base_qty"`
	// Price is the average fill, Expected what the book predicted and Quoted
	// the best price, both at the decision.
	Price    decimal.NullDecimal `json:"price"`
	Expected decimal.NullDecimal `json:"expected_price"`
	Quoted   decimal.NullDecimal `json:"quoted_price"`
	Fee      decimal.NullDecimal `json:"fee"`
	// DecidedAt is when the chunk was decided, SentAt when this order was
	// handed to the venue, DoneAt when its result was known.
	DecidedAt *time.Time `json:"decided_at"`
	SentAt    *time.Time `json:"sent_at"`
	DoneAt    *time.Time `json:"done_at"`
}

// Hold is a work order that is held, or no longer.
type Hold struct {
	Held   bool   `json:"held"`
	Reason string `json:"reason"`
	// Detail is our own words for it, never a venue's.
	Detail    string `json:"detail"`
	HeldForMs int64  `json:"held_for_ms"`
}

// End is the summary of a work order that ended.
type End struct {
	Reason    string          `json:"reason"`
	Total     decimal.Decimal `json:"total_base_qty"`
	Filled    decimal.Decimal `json:"filled_base_qty"`
	Chunks    int             `json:"chunks"`
	LastedMs  int64           `json:"lasted_ms"`
	WaitedMs  int64           `json:"waited_ms"`
	RuleIndex int             `json:"rule"`
	// SpreadGot is the spread the chunks filled at, SpreadAtArm the one when
	// the order was accepted: null where there is none.
	SpreadGot     decimal.NullDecimal `json:"spread_got"`
	SpreadAtArm   decimal.NullDecimal `json:"spread_at_arm"`
	FundingAtArm  decimal.NullDecimal `json:"funding_apr_at_arm"`
	FundingAtEnd  decimal.NullDecimal `json:"funding_apr_at_end"`
	FundingAtOpen decimal.NullDecimal `json:"funding_apr_at_first_fill"`
}

// Summary is what a waiting work order saw since the last summary.
type Summary struct {
	ForMs  int64           `json:"for_ms"`
	Filled decimal.Decimal `json:"filled_base_qty"`
	Total  decimal.Decimal `json:"total_base_qty"`
	// Held is why it is held now, empty when it is only waiting for its rules.
	Held string `json:"held"`
	// Conditions are as last judged, and Best each one's best value in the
	// period, in the same order.
	Conditions []Condition           `json:"conditions"`
	Best       []decimal.NullDecimal `json:"best"`
}
