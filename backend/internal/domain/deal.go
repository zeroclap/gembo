package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// Deals and their timeline (issue #210, design in #205). A deal is a thin row
// created with its position: the offer the operator accepted and the request
// that accepted it. deal_events is append-only and records the decisions, and
// what nothing else sees, each written in the same statement as the position
// update it explains. Venue facts (orders, fills, funding, the ledger) stay
// where they are and are referenced, never copied.

// DealState is where a deal is. Once a deal has a position, it is derived from
// the position's status in the statement that changes it, and is never set on a
// path of its own. Before that it is proposed or armed, and ends from there
// without a position as cancelled or expired (issue #214). An armed one waits
// for its conditions, which position-manager evaluates (issue #216); nothing
// makes a proposed one yet.
type DealState string

const (
	DealStateProposed DealState = "proposed" // waiting for the operator to enter it
	DealStateArmed    DealState = "armed"    // waiting for its conditions
	DealStateExpired  DealState = "expired"  // its time ran out before it entered

	DealStateEntering  DealState = "entering"
	DealStateHeld      DealState = "held"
	DealStateExiting   DealState = "exiting"
	DealStateClosed    DealState = "closed"
	DealStateCancelled DealState = "cancelled" // cancelled or deleted: nothing was sent
	DealStateFailed    DealState = "failed"
)

// Waiting reports whether a deal in this state has not entered: it has no
// position, nothing was sent for it, and it can be cancelled.
func (s DealState) Waiting() bool {
	return s == DealStateProposed || s == DealStateArmed
}

// DealStateOf is the state of the deal of a position with this status.
func DealStateOf(s PositionStatus) DealState {
	switch s {
	case PositionStatusOpen, PositionStatusPartiallyOpen:
		return DealStateHeld
	case PositionStatusClosing:
		return DealStateExiting
	case PositionStatusClosed:
		return DealStateClosed
	case PositionStatusFailed:
		return DealStateFailed
	}
	return DealStateEntering
}

// DealEndRefused is the end reason of a failed deal that a check stopped, so
// that nothing was sent for it (issue #215): a POST /v1/deals the API refused,
// which has no position, or an open that position-manager did not send. The
// not_sent event of the deal says which check.
const DealEndRefused = "refused"

// The origins of a deal.
const (
	DealOriginOperator = "operator"
	// DealOriginLegacy is a deal made for a position from before deals: what it
	// lacks is not guessed, and its events are derived.
	DealOriginLegacy = "legacy"
	// DealOriginStrategyPrefix begins the origin of a deal that a strategy made,
	// "strategy:<name>" (issue #157). It is reserved: nothing writes it yet.
	DealOriginStrategyPrefix = "strategy:"
)

// The "enter" of a POST /v1/deals: now opens the position in the same request,
// when arms a deal that position-manager enters once its conditions are met
// (issue #216).
const (
	EnterNow  = "now"
	EnterWhen = "when"
)

// Deal is one trade, from the offer that was accepted to where it ended.
type Deal struct {
	ID             string        `json:"id"`
	UserID         string        `json:"user_id"`
	OpportunityKey string        `json:"opportunity_key"`
	Strategy       ArbitrageType `json:"strategy"`
	Origin         string        `json:"origin"`
	State          DealState     `json:"state"`
	// OfferAtCreate is the API's own read of the opportunity, or why there was
	// none; OfferShown is what the client says it showed, kept only when that is
	// another version, and OfferDrift how far apart they are (issue #209).
	OfferAtCreate Offer       `json:"offer_at_create"`
	OfferShown    *Offer      `json:"offer_shown"`
	OfferDrift    *OfferDrift `json:"offer_drift"`
	// Request is a DealRequest and Bounds a DealBounds, as JSON; a legacy deal
	// has an empty Request and no Bounds.
	Request   json.RawMessage `json:"request"`
	Bounds    json.RawMessage `json:"bounds"`
	CreatedBy Actor           `json:"created_by"`
	CreatedAt time.Time       `json:"created_at"`
	// ExpiresAt is when an armed deal stops waiting, nil of any other. It stays
	// on a deal that entered, and marks it as one that was armed.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at"`
	EndReason string     `json:"end_reason,omitempty"` // the close reason, "cancelled", "expired" or DealEndRefused
	// PositionID is the position of the deal, empty once that was deleted.
	PositionID string `json:"position_id,omitempty"`
}

// DealRequest is the create request as it was validated. It holds credential
// IDs, never a key.
type DealRequest struct {
	Symbol            string          `json:"symbol"`
	LongExchangeID    string          `json:"long_exchange_id"`
	LongCredentialID  string          `json:"long_credential_id"`
	ShortExchangeID   string          `json:"short_exchange_id"`
	ShortCredentialID string          `json:"short_credential_id"`
	SizeType          SizeType        `json:"size_type"`
	RequestedSize     decimal.Decimal `json:"requested_size"`
	PortionSize       decimal.Decimal `json:"portion_size"`
	PriceMin          decimal.Decimal `json:"price_min"`
	PriceMax          decimal.Decimal `json:"price_max"`
	MaxImpactPct      decimal.Decimal `json:"max_impact_pct"`
	Leverage          int             `json:"leverage"`
	MarginCapital     decimal.Decimal `json:"margin_capital"`
	TargetSpreadPct   decimal.Decimal `json:"target_spread_pct"`
	StopLossSpreadPct decimal.Decimal `json:"stop_loss_spread_pct"`
	MaxHoldDuration   int64           `json:"max_hold_duration"`
}

// DealBounds is what the operator required of the offer the API read, or, of an
// armed deal, of the offer position-manager enters on.
type DealBounds struct {
	MinNetAPR     *decimal.Decimal `json:"min_net_apr,omitempty"`
	MinNetSpread  *decimal.Decimal `json:"min_net_spread,omitempty"`
	MaxOfferAgeMs int64            `json:"max_offer_age_ms,omitempty"`
	// MinTopUSD is the least that can be traded at the quoted prices going in,
	// the offer's entry_top_usd. Only an armed deal has it.
	MinTopUSD *decimal.Decimal `json:"min_top_usd,omitempty"`
}

// ActorKind is who made an event.
type ActorKind string

const (
	ActorOperator        ActorKind = "operator"         // a request to the API
	ActorPositionManager ActorKind = "position_manager" // carrying out a request
	ActorReactor         ActorKind = "reactor"          // the position feed reactions
	ActorSpreadMonitor   ActorKind = "spread_monitor"
	ActorRollback        ActorKind = "rollback"  // undoing an open that did not complete
	ActorReconcile       ActorKind = "reconcile" // position-manager's startup reconciliation
	// ActorStrategy is what decides an entry on its own: position-manager's
	// evaluator of armed deals (issue #216), and later a strategy (issue #157).
	ActorStrategy ActorKind = "strategy"
	ActorUnknown  ActorKind = "unknown" // of a backfilled event
)

// Actor says who did something. It never holds a token: TokenID is the token's
// id ("jti"), which names the sign-in (issue #112).
type Actor struct {
	Kind    ActorKind `json:"kind"`
	UserID  string    `json:"user_id,omitempty"`  // operator
	TokenID string    `json:"token_id,omitempty"` // operator
	Client  string    `json:"client,omitempty"`   // the User-Agent, cut short; gembo sends "gembo/<version>"
	Path    string    `json:"path,omitempty"`     // the order guard path of an automatic actor
}

// MaxActorClientBytes is how much of a User-Agent an Actor keeps.
const MaxActorClientBytes = 64

// DealEvent is one entry of a deal's timeline. The store fills ID, DealID and
// Derived; a writer names the position by PositionID and UserID.
type DealEvent struct {
	ID         int64           `json:"id"`
	DealID     string          `json:"deal_id"`
	UserID     string          `json:"user_id"`
	PositionID string          `json:"position_id,omitempty"` // empty once the position was deleted
	At         time.Time       `json:"at"`
	Kind       DealEventKind   `json:"kind"`
	Actor      Actor           `json:"actor"`
	V          int             `json:"v"` // the schema of the payload of this kind
	Payload    json.RawMessage `json:"payload"`
	Derived    bool            `json:"derived"` // true only for backfilled events
}

// DealEventVersion is the payload schema every kind is written with today.
const DealEventVersion = 1

// DealEventKind names what happened. Its payload type is named beside it.
type DealEventKind string

const (
	EventCreated       DealEventKind = "created"       // CreatedEvent
	EventOpening       DealEventKind = "opening"       // OpeningEvent
	EventStep          DealEventKind = "step"          // StepEvent
	EventNotSent       DealEventKind = "not_sent"      // NotSentEvent: nothing was sent, so no order row says it
	EventFeedHeld      DealEventKind = "feed_held"     // FeedEvent
	EventFeedReleased  DealEventKind = "feed_released" // FeedEvent
	EventOpened        DealEventKind = "opened"        // OpenedEvent
	EventFailed        DealEventKind = "failed"        // ErrorEvent: the position failed, holding nothing
	EventRollback      DealEventKind = "rollback"      // RollbackEvent
	EventSizeRequested DealEventKind = "size_change_requested"
	EventSizeChanged   DealEventKind = "size_changed"       // SizeEvent
	EventSizeFailed    DealEventKind = "size_change_failed" // SizeEvent
	EventRebalanced    DealEventKind = "rebalanced"         // RebalancedEvent
	EventMarginRequest DealEventKind = "margin_transfer_requested"
	EventMarginDone    DealEventKind = "margin_transferred"     // MarginEvent
	EventMarginFailed  DealEventKind = "margin_transfer_failed" // MarginEvent
	// EventMarginUnknown is a transfer that was sent and that the venue does not
	// show one way or the other.
	EventMarginUnknown DealEventKind = "margin_transfer_unknown" // MarginEvent
	// EventMarginTopUpSet is automatic top-up switched on, changed or off, and
	// EventMarginBlocked a leg that needed margin and was given none (issue
	// #377).
	EventMarginTopUpSet DealEventKind = "margin_topup_set"     // MarginTopUpEvent
	EventMarginBlocked  DealEventKind = "margin_topup_blocked" // MarginBlockedEvent
	// EventMarginCloseSet is closing in time switched on, changed or off, and
	// EventMarginCloseBlocked a position that was due to be closed and was not
	// (issue #379). A close that is asked for is EventCloseRequested.
	EventMarginCloseSet     DealEventKind = "margin_close_set"     // MarginCloseEvent
	EventMarginCloseBlocked DealEventKind = "margin_close_blocked" // MarginCloseBlockedEvent
	EventCloseRequested     DealEventKind = "close_requested"      // CloseRequestedEvent
	EventExitSnapshot       DealEventKind = "exit_snapshot"        // ExitSnapshot, of an operator's close
	EventCloseNotSent       DealEventKind = "close_not_sent"       // ErrorEvent
	EventCloseFailed        DealEventKind = "close_failed"         // ErrorEvent
	EventOrderUnknown       DealEventKind = "order_unknown"        // OrderEvent
	EventOrderResolved      DealEventKind = "order_resolved"       // OrderEvent
	EventClosed             DealEventKind = "closed"               // ClosedEvent
	EventCancelled          DealEventKind = "cancelled"            // CancelledEvent
	EventArmed              DealEventKind = "armed"                // ArmedEvent
	EventTriggered          DealEventKind = "triggered"            // TriggeredEvent: an armed deal's conditions were met
	EventExpired            DealEventKind = "expired"              // ExpiredEvent
	EventLiquidation        DealEventKind = "liquidation_detected" // LiquidationEvent: the venue forced contracts off a leg
	EventLegLost            DealEventKind = "leg_lost"             // LegLostEvent: the venue holds less of a leg than Gembo records
	// The events of a work order (issue #362).
	EventWorkChunk   DealEventKind = "work_chunk"   // WorkChunkEvent: a rule held, and a chunk was sent
	EventWorkHeld    DealEventKind = "work_held"    // WorkHeldEvent: something keeps the order from sending
	EventWorkEnded   DealEventKind = "work_ended"   // WorkEndedEvent: the entry, or the whole order, ended
	EventWorkChanged DealEventKind = "work_changed" // WorkChangedEvent: the operator set, changed or cancelled rules
)

// WorkChunkEvent is a chunk that was sent because a rule held.
type WorkChunkEvent struct {
	Phase WorkPhase `json:"phase"`
	Chunk int       `json:"chunk"`
	// Rule is the number of the rule, from 1; 0 for a close of the whole on a
	// stop-loss or max hold, which Trigger names.
	Rule    int             `json:"rule"`
	Trigger string          `json:"trigger"`
	BaseQty decimal.Decimal `json:"base_qty"`
}

// WorkHeldEvent is why a work order whose rules hold does not send.
type WorkHeldEvent struct {
	Phase  WorkPhase `json:"phase"`
	Reason string    `json:"reason"`
	Detail string    `json:"detail"`
}

// WorkEndedEvent is the end of an entry, or of the whole order.
type WorkEndedEvent struct {
	Phase  WorkPhase `json:"phase"`
	Reason string    `json:"reason"`
	// Exit says that exit rules go on after the entry ended.
	Exit bool `json:"exit"`
	// Summary is what the side that ended had filled.
	Summary *WorkSummary `json:"summary,omitempty"`
}

// WorkChangedEvent is the operator setting, changing or cancelling rules.
type WorkChangedEvent struct {
	Action string      `json:"action"` // "set", "changed" or "cancelled"
	Entry  *EntryTerms `json:"entry,omitempty"`
	Exit   *ExitTerms  `json:"exit,omitempty"`
}

// ArmedEvent is the acceptance of a deal that waits: what it waits for, until
// when, and the offer as the API read it then, or why there was none.
type ArmedEvent struct {
	ExpiresAt    time.Time       `json:"expires_at"`
	Bounds       DealBounds      `json:"bounds"`
	MaxImpactPct decimal.Decimal `json:"max_impact_pct"`
	OfferVersion string          `json:"offer_version,omitempty"`
	Absent       OfferAbsence    `json:"absent,omitempty"`
}

// TriggeredEvent is an armed deal entering: the offer it acted on, which is also
// the deal's offer_at_create from then on. The store adds position_id.
type TriggeredEvent struct {
	OfferVersion string              `json:"offer_version"`
	NetAPRPct    decimal.NullDecimal `json:"net_apr_pct"`    // of a funding offer
	NetSpreadPct decimal.NullDecimal `json:"net_spread_pct"` // of a spread offer
	EntryTopUSD  decimal.NullDecimal `json:"entry_top_usd"`
}

// ExpiredEvent is an armed deal whose time ran out.
type ExpiredEvent struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// CreatedEvent is the acceptance. The store adds position_id.
type CreatedEvent struct {
	OfferVersion string       `json:"offer_version,omitempty"`
	Absent       OfferAbsence `json:"absent,omitempty"`
}

// OpeningEvent is position-manager taking the open. StepsTotal is 0 for an open
// sent in one order per leg.
type OpeningEvent struct {
	StepsTotal int `json:"steps_total"`
}

// StepOutcome is what became of one portion of an open.
type StepOutcome string

const (
	StepFilled  StepOutcome = "filled"  // both legs filled
	StepPartial StepOutcome = "partial" // something filled and the portion did not complete
	StepStopped StepOutcome = "stopped" // not sent, or nothing of it filled
)

// StepEvent is one portion of an open; a single-shot open is one step.
type StepEvent struct {
	N                  int          `json:"n"`
	Outcome            StepOutcome  `json:"outcome"`
	StopReason         StopReason   `json:"stop_reason,omitempty"`
	LongClientOrderID  string       `json:"long_client_order_id,omitempty"`
	ShortClientOrderID string       `json:"short_client_order_id,omitempty"`
	FilledBaseQty      LegBaseQuant `json:"filled_base_qty"`
}

// LegBaseQuant is a base quantity on each leg.
type LegBaseQuant struct {
	Long  decimal.Decimal `json:"long"`
	Short decimal.Decimal `json:"short"`
}

// NotSentRule says what kept an order from being sent.
type NotSentRule string

const (
	RuleOrderGuard    NotSentRule = "order_guard"
	RuleDepth         NotSentRule = "depth"          // the max impact
	RuleOrderLimits   NotSentRule = "order_limits"   // a venue's minimum or step
	RulePriceExceeded NotSentRule = "price_exceeded" // the price range of a stepped open
	// The rules of a create that the API refused (issue #215).
	RuleOffer           NotSentRule = "offer"            // a bound of the request on the offer
	RuleSpreadThreshold NotSentRule = "spread_threshold" // a target or stop-loss already met, or not checkable
	// The rules that only an armed entry has (issue #216).
	RuleFeed        NotSentRule = "feed"        // a leg's position feed is not current
	RuleCredential  NotSentRule = "credential"  // a credential of the deal cannot be used
	RuleInterrupted NotSentRule = "interrupted" // position-manager stopped before the first order
)

// NotSentEvent is something that was not sent, and why. Code is the API's error
// code, when the API refused the create.
type NotSentEvent struct {
	What   string      `json:"what"`
	Rule   NotSentRule `json:"rule"`
	Code   string      `json:"code,omitempty"`
	Detail string      `json:"detail"`
}

// FeedEvent is an automatic order held, or no longer held, for a position feed
// that is not current (issue #68). AgeMs is null when nothing says how old the
// feed is.
type FeedEvent struct {
	Path         string `json:"path"`
	Venue        string `json:"venue"`
	CredentialID string `json:"credential_id"`
	AgeMs        *int64 `json:"age_ms"`
}

// OpenedEvent is a position that is now held.
type OpenedEvent struct {
	Status         PositionStatus `json:"status"`
	StepsCompleted int            `json:"steps_completed"`
}

// ErrorEvent is why something did not happen.
type ErrorEvent struct {
	Error string `json:"error"`
}

// RollbackEvent is what undoing one leg of an open left: "closed", or "held"
// when the venue may still hold some of it.
type RollbackEvent struct {
	Leg     string `json:"leg"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// The outcomes of a rollback.
const (
	RollbackClosed = "closed"
	RollbackHeld   = "held"
)

// SizeEvent is a size increase or reduction, of BaseQty on both legs.
type SizeEvent struct {
	Action  string          `json:"action"` // "increase" or "reduce"
	BaseQty decimal.Decimal `json:"base_qty"`
	Error   string          `json:"error,omitempty"`
}

// RebalancedEvent is the reactor reducing Leg to match a partial close of the
// other.
type RebalancedEvent struct {
	Leg       string          `json:"leg"`
	BaseQty   decimal.Decimal `json:"base_qty"`
	Contracts decimal.Decimal `json:"contracts"`
}

// MarginEvent is a transfer of isolated margin on one leg.
type MarginEvent struct {
	TransferID string          `json:"transfer_id,omitempty"`
	Leg        string          `json:"leg"`
	Amount     decimal.Decimal `json:"amount"`
	Error      string          `json:"error,omitempty"`
	// Unknown is that the venue does not show whether it was made.
	Unknown bool `json:"unknown,omitempty"`
	// Auto is that position-manager asked for it by the position's opt-in (issue
	// #377), not an operator.
	Auto bool `json:"auto,omitempty"`
}

// MarginTopUpEvent is automatic top-up switched on for a position, changed, or
// switched off.
type MarginTopUpEvent struct {
	Enabled    bool                `json:"enabled"`
	TriggerPct decimal.NullDecimal `json:"trigger_pct"`
	TargetPct  decimal.NullDecimal `json:"target_pct"`
}

// MarginBlockedEvent is a leg that needs margin and was given none. It is written
// once for each reason of an episode.
type MarginBlockedEvent struct {
	Leg    string     `json:"leg"`
	Reason TopUpBlock `json:"reason"`
	// DistancePct is how far the leg was from liquidation, and Needed the margin
	// it was short of, when they could be worked out.
	DistancePct decimal.NullDecimal `json:"distance_pct"`
	Needed      decimal.NullDecimal `json:"needed"`
	// Detail is what the guard or the venue said, redacted.
	Detail string `json:"detail,omitempty"`
}

// MarginCloseEvent is closing in time switched on for a position, changed, or
// switched off.
type MarginCloseEvent struct {
	Enabled  bool                `json:"enabled"`
	ClosePct decimal.NullDecimal `json:"close_pct"`
}

// MarginCloseBlockedEvent is a position that was due to be closed and was not.
// It is written once for each reason of an episode.
type MarginCloseBlockedEvent struct {
	Leg    string     `json:"leg"`
	Reason CloseBlock `json:"reason"`
	// DistancePct is how far the leg was from liquidation, and ClosePct the
	// level of the opt-in.
	DistancePct decimal.NullDecimal `json:"distance_pct"`
	ClosePct    decimal.NullDecimal `json:"close_pct"`
	// Detail is what the guard or the venue said, redacted.
	Detail string `json:"detail,omitempty"`
}

// CloseRequestedEvent is who asked for a close and, when an automatic path
// decided it, what the market showed. An operator's snapshot is taken after the
// close was asked for and is an exit_snapshot of its own.
type CloseRequestedEvent struct {
	Reason CloseReason   `json:"reason"`
	Exit   *ExitSnapshot `json:"exit,omitempty"`
}

// Where an ExitSnapshot was taken from.
const (
	ExitInHand           = "in_hand"            // what the deciding path already held
	ExitRedisAfterSignal = "redis_after_signal" // read after position-manager was asked
	ExitUnavailable      = "unavailable"
)

// ExitSnapshot is what was known of the market when a close was asked for. No
// close reads a book, and none waits on a snapshot.
type ExitSnapshot struct {
	TakenAt       time.Time             `json:"taken_at"`
	Source        string                `json:"source"`
	Unavailable   string                `json:"unavailable,omitempty"` // why something is missing
	ExitSpreadPct decimal.NullDecimal   `json:"exit_spread_pct"`       // what ExitSpreadPct measures
	Trigger       *ExitTrigger          `json:"trigger,omitempty"`     // automatic closes only
	Offer         *Offer                `json:"offer,omitempty"`       // the pair's current offer
	Quotes        map[string]QuoteTimes `json:"quotes,omitempty"`      // per venue
}

// The rules of an ExitTrigger.
const (
	TriggerTargetReached = "target_reached"
	TriggerStopLoss      = "stop_loss"
	TriggerTimeout       = "timeout"
	TriggerLegGone       = "leg_gone"
	TriggerExitRule      = "exit_rule" // observed and threshold are its first condition's
	// TriggerLiquidationRisk is a leg at or under the level of its position's
	// opt-in: observed is its distance to liquidation and threshold the level.
	TriggerLiquidationRisk = "liquidation_risk"
)

// ExitTrigger is the rule that fired and what it saw: a spread in percent, or
// seconds held.
type ExitTrigger struct {
	Rule      string          `json:"rule"`
	Observed  decimal.Decimal `json:"observed"`
	Threshold decimal.Decimal `json:"threshold"`
}

// OrderEvent is an order whose result was unknown, and then what the venue said.
// Outcome is "unknown", the venue's own status, or "not_found".
type OrderEvent struct {
	ClientOrderID string `json:"client_order_id"`
	Outcome       string `json:"outcome"`
	Error         string `json:"error,omitempty"`
}

// The outcomes of an OrderEvent that are not a venue's status.
const (
	OrderOutcomeUnknown  = "unknown"
	OrderOutcomeNotFound = "not_found"
)

// ClosedEvent is the end of a position.
type ClosedEvent struct {
	CloseReason     CloseReason     `json:"close_reason"`
	TotalFundingPnL decimal.Decimal `json:"total_funding_pnl"`
	// Work is what the exit of a work order had filled, when its own close
	// ended the position (issue #371).
	Work *WorkSummary `json:"work,omitempty"`
}

// LiquidationEvent is one order of the venue's own that took contracts off a leg,
// a liquidation or an auto-deleveraging (issue #221). The amounts are of its
// trades seen when it was detected; the fills are the record of what they were.
type LiquidationEvent struct {
	Leg       string          `json:"leg"`
	Venue     string          `json:"venue"`
	Kind      ForcedClose     `json:"kind"`
	At        time.Time       `json:"at"` // of the last of those trades
	Contracts decimal.Decimal `json:"contracts"`
	BaseQty   decimal.Decimal `json:"base_qty"`
	Price     decimal.Decimal `json:"price"` // their average
	// VenueOrderID is the venue's order, or its trade where it names none. A
	// deal's timeline holds each once.
	VenueOrderID string `json:"venue_order_id"`
}

// CancelledEvent is a deal that ended with nothing sent: a pending position that
// was removed, or a proposed or armed deal that the operator cancelled. Reason is
// "not_delivered" when position-manager never had the request, "before_entry" for
// a deal cancelled before it had a position, and empty for a delete.
type CancelledEvent struct {
	Reason string `json:"reason,omitempty"`
}

// The reasons of a CancelledEvent.
const (
	CancelledNotDelivered = "not_delivered" // a create that was taken back
	CancelledBeforeEntry  = "before_entry"  // a proposed or armed deal (issue #214)
)
