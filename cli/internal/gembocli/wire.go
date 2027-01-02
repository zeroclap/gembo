package gembocli

// The types the API's replies are read into (issue #114). They are the CLI's
// own: the CLI is a client of the API and links none of the backend's code, so
// each type holds only the fields a command reads, under the JSON name the API
// writes them with. A field the API adds is ignored until a command needs it;
// when one does, it is added here with the same name and type the backend's
// internal/domain gives it.
//
// Nothing here is checked by the compiler against the backend. The backend's
// own tests do it, in internal/service/api: gembocli_contract_test.go runs the
// built CLI against the real handlers, and gembocli_wire_test.go compares this
// file's JSON names, types and constants with internal/domain's, and fails on
// one that has no counterpart. Add a field or a constant here only with the
// name, type and value the backend writes, and do not rename one without
// changing the API.

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// CloseNotSentNote starts the error message of a position whose close was not
// sent and that is therefore still held. position-manager writes it and this
// command line reads it.
const CloseNotSentNote = "close not sent: "

// The error message position-manager leaves on a position when a size change
// does not go through: what was asked for, then ChangeFailedNote or
// ChangeNotSentNote (the order guard refused it), then why.
const (
	SizeChangeNote = "size %s of %s" // the action and the base quantity

	ChangeFailedNote  = " failed: "
	ChangeNotSentNote = " not sent: "
)

// MarginTransferState is how far a margin transfer got.
type MarginTransferState string

const (
	MarginTransferRequested MarginTransferState = "requested"
	MarginTransferSending   MarginTransferState = "sending"
	MarginTransferDone      MarginTransferState = "done"
	MarginTransferFailed    MarginTransferState = "failed"
	MarginTransferUnknown   MarginTransferState = "unknown"
)

// MarginSource is who asked for a margin transfer.
type MarginSource string

// MarginByAutoTopUp is position-manager, by the position's opt-in (issue #377).
const MarginByAutoTopUp MarginSource = "auto"

// MarginTopUpSettings are a position's opt-in to automatic margin top-up.
type MarginTopUpSettings struct {
	Enabled    bool                `json:"enabled"`
	TriggerPct decimal.NullDecimal `json:"trigger_pct"`
	TargetPct  decimal.NullDecimal `json:"target_pct"`
	Legs       []MarginTopUpLeg    `json:"legs"`
}

// MarginTopUpLeg is what is said of one leg of the position.
type MarginTopUpLeg struct {
	Leg        string `json:"leg"`
	ExchangeID string `json:"exchange_id"`
	Covered    bool   `json:"covered"`
	Why        string `json:"why,omitempty"`
}

// MarginCloseSettings are a position's opt-in to being closed before a venue
// takes one of its legs (issue #379).
type MarginCloseSettings struct {
	Enabled  bool                `json:"enabled"`
	ClosePct decimal.NullDecimal `json:"close_pct"`
}

// MarginFigures is what the venue stated of a leg when it was read for a
// transfer.
type MarginFigures struct {
	Collateral       decimal.Decimal `json:"collateral"`
	LiquidationPrice decimal.Decimal `json:"liquidation_price"`
}

// MarginTransfer is one top-up of one leg, from GET
// /v1/positions/{id}/margin-transfers and the reply that asks for one.
type MarginTransfer struct {
	ID          string              `json:"id"`
	Leg         string              `json:"leg"`
	Coin        string              `json:"coin"`
	Amount      decimal.Decimal     `json:"amount"`
	State       MarginTransferState `json:"state"`
	Error       string              `json:"error,omitempty"`
	Source      MarginSource        `json:"source"`
	RequestedAt time.Time           `json:"requested_at"`
	Before      *MarginFigures      `json:"before,omitempty"`
	After       *MarginFigures      `json:"after,omitempty"`
}

// PositionStatus is the lifecycle state of a position.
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

// CloseReason says why a position was closed.
type CloseReason string

// CloseReasonFailed means not closed: a close or a rollback did not complete,
// and the position is still held.
const CloseReasonFailed CloseReason = "close_failed"

// SizeType says how the size of a position is given.
type SizeType string

const (
	SizeTypePrice    SizeType = "price"
	SizeTypeQuantity SizeType = "quantity"
)

// StopReason says why an open stopped before all of it was sent.
type StopReason string

// StopReasonNone is the empty reason: all the steps completed.
const StopReasonNone StopReason = ""

// ArbitrageType is the strategy of a position.
type ArbitrageType string

// The strategy of a position, and the kind of an opportunity. A position is a
// spread one when it is ArbitrageTypeSpread; any other is funding.
const (
	ArbitrageTypeFunding ArbitrageType = "funding"
	ArbitrageTypeSpread  ArbitrageType = "spread"
)

// TradingPause is your own pause of trading (issue #398), and what can open
// once it is over.
type TradingPause struct {
	PausedAt       *time.Time `json:"paused_at"`
	WaitingTrades  int        `json:"waiting_trades"`
	WaitingEntries int        `json:"waiting_entries"`
}

// Health is what GET /v1/health serves.
type Health struct {
	Status              string                 `json:"status"`
	FundingHistory      []FundingHistoryReport `json:"funding_history"`
	FundingHistoryError string                 `json:"funding_history_error"`
}

// AdminHealth is what GET /v1/health of the admin API serves, which is how
// gembo-admin knows that API from the trading one.
type AdminHealth struct {
	Status      string `json:"status"`
	API         string `json:"api"`
	Environment string `json:"environment"`
}

// adminAPIName is the name the admin API gives itself.
const adminAPIName = "admin"

// FundingHistoryReport is one venue's row of a health reply.
type FundingHistoryReport struct {
	FundingHistoryStatus
	Reported                   bool   `json:"reported"`
	NewestSettlementAgeSeconds *int64 `json:"newest_settlement_age_seconds"`
}

// FundingHistoryStatus counts the contracts of a venue by how far the
// collector has come with the funding history of each.
type FundingHistoryStatus struct {
	ExchangeID string `json:"exchange_id"`
	Tracked    int    `json:"tracked"`
	Complete   int    `json:"complete"`
	Pending    int    `json:"pending"`
	Errors     int    `json:"errors"`
}

// DealState is where a deal is, derived from its position's status once it has
// one.
type DealState string

// dealArmed is the state of a deal that waits for its conditions.
const (
	dealProposed DealState = "proposed"
	dealArmed    DealState = "armed"
)

// guardPathArmedEntry, guardPathExitOrder and guardPathMarginClose are the names
// of armed entry, of exit orders and of closing in time among the automatic paths
// of the order guard.
const (
	guardPathArmedEntry  = "armed_entry"
	guardPathExitOrder   = "exit_order"
	guardPathMarginClose = "margin_close"
)

// The phases of a work order, and the state of one that has ended.
const (
	workPhaseEntry = "entry"
	workPhaseExit  = "exit"
	workEnded      = "ended"
)

// Condition is one comparison of a rule (issue #362).
type Condition struct {
	Figure string          `json:"figure"`
	Op     string          `json:"op"`
	Limit  decimal.Decimal `json:"limit"`
}

// Rule is conditions that must all hold; of several rules any one is enough.
type Rule struct {
	Conditions []Condition `json:"conditions"`
	AllAtOnce  bool        `json:"all_at_once,omitempty"`
}

// EntryTerms are how a work order enters.
type EntryTerms struct {
	Rules        []Rule          `json:"rules"`
	ChunkSize    decimal.Decimal `json:"chunk_size"`
	ConfirmForMs int64           `json:"confirm_for_ms"`
	MaxImpactPct decimal.Decimal `json:"max_impact_pct"`
	ExpiresAt    time.Time       `json:"expires_at"`
}

// ExitTerms are how a work order exits.
type ExitTerms struct {
	Rules             []Rule          `json:"rules"`
	ChunkSize         decimal.Decimal `json:"chunk_size"`
	SizeType          string          `json:"size_type"`
	ConfirmForMs      int64           `json:"confirm_for_ms"`
	StopLossSpreadPct decimal.Decimal `json:"stop_loss_spread_pct"`
	MaxHoldMs         int64           `json:"max_hold_ms"`
	AtMaxHold         string          `json:"at_max_hold"`
}

// WorkProgress is what a work order's chunks filled.
type WorkProgress struct {
	EntryDone   decimal.Decimal `json:"entry_done"`
	EntryChunks int             `json:"entry_chunks"`
	ExitBaseQty decimal.Decimal `json:"exit_base_qty"`
	ExitChunks  int             `json:"exit_chunks"`
	ExitTrigger string          `json:"exit_trigger,omitempty"`
}

// WorkOrder is the entry and exit of one deal by rules.
type WorkOrder struct {
	ID              string       `json:"id"`
	DealID          string       `json:"deal_id"`
	PositionID      string       `json:"position_id,omitempty"`
	Symbol          string       `json:"symbol"`
	LongExchangeID  string       `json:"long_exchange_id"`
	ShortExchangeID string       `json:"short_exchange_id"`
	Phase           string       `json:"phase"`
	State           string       `json:"state"`
	Entry           *EntryTerms  `json:"entry"`
	Exit            *ExitTerms   `json:"exit"`
	Progress        WorkProgress `json:"progress"`
	HoldReason      string       `json:"hold_reason,omitempty"`
	HoldDetail      string       `json:"hold_detail,omitempty"`
	EntryEndReason  string       `json:"entry_end_reason,omitempty"`
	EndReason       string       `json:"end_reason,omitempty"`
	CreatedAt       time.Time    `json:"created_at"`
	EndedAt         *time.Time   `json:"ended_at"`
}

// WorkConditionNow is one condition with what its figure reads now.
type WorkConditionNow struct {
	Figure  string              `json:"figure"`
	Op      string              `json:"op"`
	Limit   decimal.Decimal     `json:"limit"`
	Value   decimal.NullDecimal `json:"value"`
	Unknown string              `json:"unknown,omitempty"`
	Met     bool                `json:"met"`
}

// WorkRuleNow is one rule of the phase a work order is in, as it reads now.
type WorkRuleNow struct {
	Rule       int                `json:"rule"`
	Met        bool               `json:"met"`
	AllAtOnce  bool               `json:"all_at_once"`
	Conditions []WorkConditionNow `json:"conditions"`
}

// WorkNow is what a running order's rules read now.
type WorkNow struct {
	ReadAt           time.Time         `json:"read_at"`
	Rules            []WorkRuleNow     `json:"rules"`
	StopLoss         *WorkConditionNow `json:"stop_loss"`
	EntryExpiresInMs *int64            `json:"entry_expires_in_ms"`
	MaxHoldInMs      *int64            `json:"max_hold_in_ms"`
}

// WorkOrderView is a work order as GET /v1/work-orders serves it.
type WorkOrderView struct {
	WorkOrder
	SizeType      string              `json:"size_type"`
	RequestedSize decimal.Decimal     `json:"requested_size"`
	EntrySpread   decimal.NullDecimal `json:"entry_spread"`
	ExitSpread    decimal.NullDecimal `json:"exit_spread"`
	Now           *WorkNow            `json:"now"`
}

// WorkWarnings is what the reply to a change of a work order warns of.
type WorkWarnings struct {
	Warnings []string `json:"warnings"`
}

// ArmedRules is what the reply to arming a deal with rules has beside the deal.
type ArmedRules struct {
	WorkOrder WorkOrderView `json:"work_order"`
	Warnings  []string      `json:"warnings"`
}

// OfferSchema says how a stored offer is to be read; 0 is one from before offers
// were typed.
type OfferSchema int

// OfferAbsence says why there is no opportunity in an offer.
type OfferAbsence string

// ActorKind is who made an event of a deal.
type ActorKind string

// DealEventKind names what happened to a deal.
type DealEventKind string

// Offer is one opportunity as somebody read it, or why there is none.
type Offer struct {
	Schema    OfferSchema  `json:"schema"`
	Key       string       `json:"key"`
	Version   string       `json:"version,omitempty"`
	Absent    OfferAbsence `json:"absent,omitempty"`
	Arbitrage *Arbitrage   `json:"arbitrage,omitempty"`
	ReadAt    time.Time    `json:"read_at,omitzero"`
}

// Actor is who did something to a deal. It holds no token.
type Actor struct {
	Kind   ActorKind `json:"kind"`
	Client string    `json:"client,omitempty"`
	Path   string    `json:"path,omitempty"`
}

// Deal is one trade, from the offer that was accepted to where it ended.
type Deal struct {
	ID             string     `json:"id"`
	OpportunityKey string     `json:"opportunity_key"`
	Origin         string     `json:"origin"`
	State          DealState  `json:"state"`
	OfferAtCreate  Offer      `json:"offer_at_create"`
	OfferShown     *Offer     `json:"offer_shown"`
	CreatedBy      Actor      `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	EndedAt        *time.Time `json:"ended_at"`
	EndReason      string     `json:"end_reason,omitempty"`
	PositionID     string     `json:"position_id,omitempty"`
}

// DealEvent is one entry of a deal's timeline. The payload is by its kind.
type DealEvent struct {
	At      time.Time       `json:"at"`
	Kind    DealEventKind   `json:"kind"`
	Actor   Actor           `json:"actor"`
	Payload json.RawMessage `json:"payload"`
	Derived bool            `json:"derived"`
}

// DealTrace is one deal and what is known of each of its phases, as
// GET /v1/deals/{id} serves it.
type DealTrace struct {
	Deal    Deal          `json:"deal"`
	Events  []DealEvent   `json:"events"`
	Offer   TraceOffer    `json:"offer"`
	Entry   TraceEntry    `json:"entry"`
	Held    TraceHeld     `json:"held"`
	Funding *TraceFunding `json:"funding"` // null for a spread deal
	Exit    TraceExit     `json:"exit"`
	Result  TraceResult   `json:"result"`
	Rules   *TraceRules   `json:"rules"` // null for a deal with no work order
	Orders  []TraceOrder  `json:"orders"`
	Gaps    []TraceGap    `json:"gaps"`
}

// TraceGap is something a phase of a deal does not say, and why.
type TraceGap struct {
	Phase  string `json:"phase"`
	Reason string `json:"reason"`
}

// OfferDrift is how far what was shown is from what the API read.
type OfferDrift struct {
	NetAPRDelta    decimal.NullDecimal `json:"net_apr_delta"`
	NetSpreadDelta decimal.NullDecimal `json:"net_spread_delta"`
	ShownAgeMs     *int64              `json:"shown_age_ms"`
}

// DealBounds is what the operator required of the offer the API read.
type DealBounds struct {
	MinNetAPR     *decimal.Decimal `json:"min_net_apr,omitempty"`
	MinNetSpread  *decimal.Decimal `json:"min_net_spread,omitempty"`
	MaxOfferAgeMs int64            `json:"max_offer_age_ms,omitempty"`
	MinTopUSD     *decimal.Decimal `json:"min_top_usd,omitempty"`
}

// TraceOffer is the offer a deal was opened on.
type TraceOffer struct {
	Typed            bool                `json:"typed"`
	Absent           OfferAbsence        `json:"absent,omitempty"`
	Version          string              `json:"version,omitempty"`
	AgeMs            *int64              `json:"age_ms"`
	NetAPRPct        decimal.NullDecimal `json:"net_apr_pct"`
	NetSpreadPct     decimal.NullDecimal `json:"net_spread_pct"`
	ShownVersion     string              `json:"shown_version,omitempty"`
	ShownRecommended *bool               `json:"shown_recommended"`
	Drift            *OfferDrift         `json:"drift"`
	Bounds           *DealBounds         `json:"bounds"`
}

// StepEvent is one portion of an open.
type StepEvent struct {
	N          int        `json:"n"`
	Outcome    string     `json:"outcome"`
	StopReason StopReason `json:"stop_reason,omitempty"`
}

// NotSentEvent is something that was not sent, and why.
type NotSentEvent struct {
	What   string `json:"what"`
	Rule   string `json:"rule"`
	Detail string `json:"detail"`
}

// TraceLeg is one leg's opening fills against the offer's quote, in basis
// points; positive is worse.
type TraceLeg struct {
	Venue      string          `json:"venue"`
	SlippageBp decimal.Decimal `json:"slippage_bp"`
}

// TraceEntry is how the position of a deal was opened.
type TraceEntry struct {
	StepsTotal        int                 `json:"steps_total"`
	Steps             []StepEvent         `json:"steps"`
	NotSent           []NotSentEvent      `json:"not_sent"`
	OpenedAt          *time.Time          `json:"opened_at"`
	Status            PositionStatus      `json:"status,omitempty"`
	ExpectedSpreadPct decimal.NullDecimal `json:"expected_spread_pct"`
	FilledSpreadPct   decimal.NullDecimal `json:"filled_spread_pct"`
	Long              *TraceLeg           `json:"long"`
	Short             *TraceLeg           `json:"short"`
	Predicted         *FillPrediction     `json:"predicted"`
}

// MarginEvent is a transfer of isolated margin on one leg.
type MarginEvent struct {
	Leg    string          `json:"leg"`
	Amount decimal.Decimal `json:"amount"`
	Error  string          `json:"error,omitempty"`
	// Unknown is a transfer that may or may not have been made.
	Unknown bool `json:"unknown,omitempty"`
	// Auto is a transfer that was made by itself (issue #377).
	Auto bool `json:"auto,omitempty"`
}

// SizeEvent is a size increase or reduction of both legs.
type SizeEvent struct {
	Action  string          `json:"action"`
	BaseQty decimal.Decimal `json:"base_qty"`
	Error   string          `json:"error,omitempty"`
}

// RebalancedEvent is a leg reduced to match a partial close of the other.
type RebalancedEvent struct {
	Leg     string          `json:"leg"`
	BaseQty decimal.Decimal `json:"base_qty"`
}

// TraceFeedHold is how often automatic orders were held for one feed.
type TraceFeedHold struct {
	Path      string `json:"path"`
	Venue     string `json:"venue"`
	Holds     int    `json:"holds"`
	HeldSecs  int64  `json:"held_secs"`
	StillHeld bool   `json:"still_held"`
}

// TraceHeld is what happened while a position was held.
type TraceHeld struct {
	HoldSecs    *int64            `json:"hold_secs"`
	FeedHolds   []TraceFeedHold   `json:"feed_holds"`
	Margin      []MarginEvent     `json:"margin"`
	SizeChanges []SizeEvent       `json:"size_changes"`
	Rebalances  []RebalancedEvent `json:"rebalances"`
}

// TraceFunding is what a funding deal was offered to be paid, and was paid.
type TraceFunding struct {
	Expected       decimal.NullDecimal `json:"expected"`
	Settlements    int                 `json:"settlements"`
	Paid           decimal.NullDecimal `json:"paid"`
	Payments       int                 `json:"payments"`
	Paid7dBaseline decimal.NullDecimal `json:"paid_7d_baseline"`
}

// ExitTrigger is the rule that fired an automatic close, and what it saw.
type ExitTrigger struct {
	Rule      string          `json:"rule"`
	Observed  decimal.Decimal `json:"observed"`
	Threshold decimal.Decimal `json:"threshold"`
}

// TraceExit is how a position was closed.
type TraceExit struct {
	CloseReason       CloseReason         `json:"close_reason,omitempty"`
	RequestedBy       *Actor              `json:"requested_by"`
	RequestedAt       *time.Time          `json:"requested_at"`
	Trigger           *ExitTrigger        `json:"trigger"`
	SnapshotSource    string              `json:"snapshot_source,omitempty"`
	SnapshotSpreadPct decimal.NullDecimal `json:"snapshot_spread_pct"`
	FilledSpreadPct   decimal.NullDecimal `json:"filled_spread_pct"`
	QualityPct        decimal.NullDecimal `json:"quality_pct"`
	Failures          []string            `json:"failures"`
}

// DealNoEdge is why a deal has no edge captured.
type DealNoEdge struct {
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// TraceResult is what a deal came to.
type TraceResult struct {
	Complete     bool                `json:"complete"`
	Issues       []string            `json:"issues"`
	Currency     string              `json:"currency,omitempty"`
	Net          decimal.NullDecimal `json:"net"`
	ExpectedNet  decimal.NullDecimal `json:"expected_net"`
	EdgeCaptured decimal.NullDecimal `json:"edge_captured"`
	NoEdge       *DealNoEdge         `json:"no_edge"`
}

// TraceOrder names an order of a deal's position.
type TraceOrder struct {
	ClientOrderID string `json:"client_order_id,omitempty"`
	ExchangeID    string `json:"exchange_id"`
	Leg           string `json:"leg"`
	Action        string `json:"action"`
	Status        string `json:"status"`
}

// DealSummary is a deal's row of GET /v1/deals.
type DealSummary struct {
	ID              string              `json:"id"`
	Symbol          string              `json:"symbol"`
	LongExchangeID  string              `json:"long_exchange_id"`
	ShortExchangeID string              `json:"short_exchange_id"`
	Strategy        ArbitrageType       `json:"strategy"`
	State           DealState           `json:"state"`
	CreatedAt       time.Time           `json:"created_at"`
	ExpiresAt       *time.Time          `json:"expires_at,omitempty"`
	EndReason       string              `json:"end_reason,omitempty"`
	NetAPRPct       decimal.NullDecimal `json:"net_apr_pct"`
	NetSpreadPct    decimal.NullDecimal `json:"net_spread_pct"`
	Currency        string              `json:"currency,omitempty"`
	Net             decimal.NullDecimal `json:"net"`
	Complete        bool                `json:"complete"`
	ExpectedNet     decimal.NullDecimal `json:"expected_net"`
	EdgeCaptured    decimal.NullDecimal `json:"edge_captured"`
	NoEdge          *DealNoEdge         `json:"no_edge"`
}

// DealReport adds up deals, by the UTC days they were created in.
type DealReport struct {
	From     string            `json:"from,omitempty"`
	To       string            `json:"to,omitempty"`
	By       string            `json:"by"`
	Strategy ArbitrageType     `json:"strategy,omitempty"`
	Total    DealReportGroup   `json:"total"`
	Groups   []DealReportGroup `json:"groups"`
	LeftOut  []DealLeftOut     `json:"left_out"`
	Rules    []DealReportRules `json:"rules"`
}

// TraceRules is how a deal that ran by rules (issue #362) was entered and
// exited.
type TraceRules struct {
	WorkOrderID           string              `json:"work_order_id"`
	Phase                 string              `json:"phase"`
	State                 string              `json:"state"`
	EndReason             string              `json:"end_reason,omitempty"`
	EntryEndReason        string              `json:"entry_end_reason,omitempty"`
	Chunks                int                 `json:"chunks"`
	WaitedSecs            *int64              `json:"waited_secs"`
	LastedSecs            *int64              `json:"lasted_secs"`
	FundingReceived       decimal.NullDecimal `json:"funding_received"`
	FundingAPRAtArm       decimal.NullDecimal `json:"funding_apr_at_arm"`
	FundingAPRAtFirstFill decimal.NullDecimal `json:"funding_apr_at_first_fill"`
	FundingAPRAtEnd       decimal.NullDecimal `json:"funding_apr_at_end"`
	Entry                 *TraceRuleSide      `json:"entry"`
	Exit                  *TraceRuleSide      `json:"exit"`
}

// TraceRuleSide is the entry or the exit of a deal that ran by rules.
type TraceRuleSide struct {
	Rules          []string            `json:"rules"`
	Rule           int                 `json:"rule"`
	Trigger        string              `json:"trigger,omitempty"`
	Chunks         int                 `json:"chunks"`
	BaseQty        decimal.Decimal     `json:"base_qty"`
	SpreadPct      decimal.NullDecimal `json:"spread_pct"`
	SpreadAtArmPct decimal.NullDecimal `json:"spread_at_arm_pct"`
}

// DealReportRules is one deal that ran by rules, in a report.
type DealReportRules struct {
	DealID     string `json:"deal_id"`
	PositionID string `json:"position_id,omitempty"`
	TraceRules
	Gaps []string `json:"gaps"`
}

// DealReportGroup is the figures of the deals with one value of the dimension.
type DealReportGroup struct {
	Key                  string               `json:"key"`
	Deals                int                  `json:"deals"`
	Closed               int                  `json:"closed"`
	Complete             int                  `json:"complete"`
	Money                []DealReportMoney    `json:"money"`
	EdgeDeals            int                  `json:"edge_deals"`
	EdgeMedian           decimal.NullDecimal  `json:"edge_median"`
	Slippage             []DealReportSlippage `json:"slippage"`
	HoldDeals            int                  `json:"hold_deals"`
	HoldP50              *int64               `json:"hold_p50_secs"`
	CloseReasons         []DealReportCount    `json:"close_reasons"`
	ExitQualityDeals     int                  `json:"exit_quality_deals"`
	ExitQualityMedianPct decimal.NullDecimal  `json:"exit_quality_median_pct"`
	NetAPRDriftDeals     int                  `json:"net_apr_drift_deals"`
	NetAPRDriftMedian    decimal.NullDecimal  `json:"net_apr_drift_median"`
	NetSpreadDriftDeals  int                  `json:"net_spread_drift_deals"`
	NetSpreadDriftMedian decimal.NullDecimal  `json:"net_spread_drift_median"`
}

// DealReportMoney is the amounts of a group in one settle currency.
type DealReportMoney struct {
	Currency         string              `json:"currency"`
	RealizedDeals    int                 `json:"realized_deals"`
	RealizedNet      decimal.Decimal     `json:"realized_net"`
	ComparedDeals    int                 `json:"compared_deals"`
	ExpectedNet      decimal.Decimal     `json:"expected_net"`
	ComparedNet      decimal.Decimal     `json:"compared_net"`
	EdgeWeighted     decimal.NullDecimal `json:"edge_weighted"`
	FundingDeals     int                 `json:"funding_deals"`
	FundingExpected  decimal.Decimal     `json:"funding_expected"`
	FundingPaid      decimal.Decimal     `json:"funding_paid"`
	BaselineDeals    int                 `json:"baseline_deals"`
	BaselineExpected decimal.Decimal     `json:"baseline_expected"`
	BaselinePaid     decimal.Decimal     `json:"baseline_paid"`
}

// DealReportSlippage is the entry slippage of the legs on one venue.
type DealReportSlippage struct {
	Venue string          `json:"venue"`
	Legs  int             `json:"legs"`
	P50Bp decimal.Decimal `json:"p50_bp"`
	P90Bp decimal.Decimal `json:"p90_bp"`
}

// DealReportCount is how many deals ended for one reason.
type DealReportCount struct {
	Reason string `json:"reason"`
	Deals  int    `json:"deals"`
}

// DealLeftOut names a deal that is not in the edge figures, and why.
type DealLeftOut struct {
	DealID string `json:"deal_id"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// LegLiquidation is a leg that the venue forced contracts off by itself: a
// liquidation or an auto-deleveraging, as Kind says.
type LegLiquidation struct {
	Leg   string    `json:"leg"`
	Kind  string    `json:"kind"`
	At    time.Time `json:"at"`
	Whole bool      `json:"whole"` // it took the last of the leg
}

// Position is what GET /v1/positions and /v1/positions/{id} serve.
type Position struct {
	ID               string          `json:"id"`
	DealID           string          `json:"deal_id,omitempty"`
	Symbol           string          `json:"symbol"`
	Status           PositionStatus  `json:"status"`
	SizeType         SizeType        `json:"size_type"`
	RequestedSize    decimal.Decimal `json:"requested_size"`
	RequestedBaseQty decimal.Decimal `json:"requested_base_qty"`

	ArbitrageType     ArbitrageType   `json:"arbitrage_type"`
	EntrySpreadPct    decimal.Decimal `json:"entry_spread_pct"`
	TargetSpreadPct   decimal.Decimal `json:"target_spread_pct"`
	StopLossSpreadPct decimal.Decimal `json:"stop_loss_spread_pct"`
	MaxHoldDuration   int64           `json:"max_hold_duration"` // seconds; 0 = no limit

	StepsCompleted int        `json:"steps_completed"`
	StepsTotal     int        `json:"steps_total"` // 0 = single-shot
	StopReason     StopReason `json:"stop_reason"`

	// The most, in percent, that the average fill of each open order may be from
	// the middle of its book; 0 = not checked. The exit impacts are what the
	// books showed closing would cost at the open; null = not known.
	MaxImpactPct       decimal.Decimal     `json:"max_impact_pct"`
	LongExitImpactPct  decimal.NullDecimal `json:"long_exit_impact_pct"`
	ShortExitImpactPct decimal.NullDecimal `json:"short_exit_impact_pct"`

	LongExchangeID    string          `json:"long_exchange_id"`
	LongCredentialID  string          `json:"long_credential_id"`
	LongEntryPrice    decimal.Decimal `json:"long_entry_price"`
	LongFilledBaseQty decimal.Decimal `json:"long_filled_base_qty"`
	LongEntryFees     decimal.Decimal `json:"long_entry_fees"`

	ShortExchangeID    string          `json:"short_exchange_id"`
	ShortCredentialID  string          `json:"short_credential_id"`
	ShortEntryPrice    decimal.Decimal `json:"short_entry_price"`
	ShortFilledBaseQty decimal.Decimal `json:"short_filled_base_qty"`
	ShortEntryFees     decimal.Decimal `json:"short_entry_fees"`

	LongExitPrice  decimal.Decimal `json:"long_exit_price"`
	LongCloseFees  decimal.Decimal `json:"long_close_fees"`
	ShortExitPrice decimal.Decimal `json:"short_exit_price"`
	ShortCloseFees decimal.Decimal `json:"short_close_fees"`

	LongMarkPrice         decimal.Decimal `json:"long_mark_price"`
	ShortMarkPrice        decimal.Decimal `json:"short_mark_price"`
	LongUnrealizedPnL     decimal.Decimal `json:"long_unrealized_pnl"`
	ShortUnrealizedPnL    decimal.Decimal `json:"short_unrealized_pnl"`
	TotalFundingPnL       decimal.Decimal `json:"total_funding_pnl"`
	LongLiquidationPrice  decimal.Decimal `json:"long_liquidation_price"`
	ShortLiquidationPrice decimal.Decimal `json:"short_liquidation_price"`
	// Collateral is the margin allocated to a leg, in the coin the leg settles in,
	// and the margin ratio
	// its maintenance margin over that: near 1 is near liquidation.
	LongCollateral   decimal.Decimal `json:"long_collateral"`
	LongMarginRatio  decimal.Decimal `json:"long_margin_ratio"`
	ShortCollateral  decimal.Decimal `json:"short_collateral"`
	ShortMarginRatio decimal.Decimal `json:"short_margin_ratio"`

	CloseReason  CloseReason      `json:"close_reason,omitempty"`
	Liquidations []LegLiquidation `json:"liquidations,omitempty"`
	ErrorMessage string           `json:"error_message,omitempty"`

	CreatedAt time.Time  `json:"created_at"`
	OpenedAt  *time.Time `json:"opened_at,omitempty"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// LegRiskUnknown is why a leg's distance to liquidation cannot be judged.
type LegRiskUnknown string

const (
	LegRiskNeverRead          LegRiskUnknown = "never_read"
	LegRiskStale              LegRiskUnknown = "stale"
	LegRiskNoLiquidationPrice LegRiskUnknown = "no_liquidation_price"
	LegRiskNoPrice            LegRiskUnknown = "no_price"
)

// LegRisk is how far one leg is from liquidation, as the API judged it.
type LegRisk struct {
	DistancePct decimal.NullDecimal `json:"distance_pct"`
	Price       decimal.NullDecimal `json:"price"`
	Unknown     LegRiskUnknown      `json:"unknown,omitempty"`
}

// PositionView is a position as GET /v1/positions and /v1/positions/{id} serve
// it: with how far each leg that holds something is from liquidation.
type PositionView struct {
	Position
	LongRisk  *LegRisk `json:"long_risk,omitempty"`
	ShortRisk *LegRisk `json:"short_risk,omitempty"`

	// Of an open funding position; the second is served by the show route alone.
	FundingTiming  *FundingTiming `json:"funding_timing,omitempty"`
	RecentPayments *FundingRecent `json:"recent_payments,omitempty"`
}

// FundingTiming is when a funding pair is paid next, and what that says of when
// to enter it or leave it (issue #366). The API works it out and gembo shows it.
// Its percentages are in percent.
type FundingTiming struct {
	Unknown    FundingTimingUnknown `json:"unknown,omitempty"`
	LongNext   *FundingDue          `json:"long_next"`
	ShortNext  *FundingDue          `json:"short_next"`
	Next       *FundingDue          `json:"next"`
	CycleHours int                  `json:"cycle_hours"`
	Entry      *FundingEntry        `json:"entry,omitempty"`
	Exit       *FundingExit         `json:"exit,omitempty"`
}

// FundingTimingUnknown says why the payments ahead cannot be told.
type FundingTimingUnknown string

const (
	FundingTimingNoRate     FundingTimingUnknown = "no_funding_rate"
	FundingTimingNoInterval FundingTimingUnknown = "unknown_interval"
	FundingTimingNoTime     FundingTimingUnknown = "unknown_payment_time"
)

// FundingDue is a funding payment that is ahead.
type FundingDue struct {
	At         time.Time           `json:"at"`
	PaymentPct decimal.Decimal     `json:"payment_pct"`
	PaymentUSD decimal.NullDecimal `json:"payment_usd"`
}

// FundingEntryAdvice is when to enter a pair, for its payments alone.
type FundingEntryAdvice string

const (
	FundingEnterNow  FundingEntryAdvice = "now"
	FundingEnterWait FundingEntryAdvice = "wait"
	FundingEntryPays FundingEntryAdvice = "pays"
)

// FundingEntry says whether waiting is worth more than entering now. What is
// after the advice is set for FundingEnterWait alone.
type FundingEntry struct {
	Advice         FundingEntryAdvice  `json:"advice"`
	AfterPaymentAt *time.Time          `json:"after_payment_at"`
	WaitUntil      *time.Time          `json:"wait_until"`
	EnterBefore    *time.Time          `json:"enter_before"`
	SavesPct       decimal.NullDecimal `json:"saves_pct"`
}

// FundingExit is the next net charge of a position, and what closing before it,
// holding through it and closing and opening again come to by CompareUntil.
type FundingExit struct {
	Charge           FundingDue          `json:"charge"`
	CloseBefore      time.Time           `json:"close_before"`
	LowestAt         time.Time           `json:"lowest_at"`
	LowestPct        decimal.Decimal     `json:"lowest_pct"`
	MadeUpAt         *time.Time          `json:"made_up_at"`
	CompareUntil     time.Time           `json:"compare_until"`
	ClosePct         decimal.Decimal     `json:"close_pct"`
	HoldPct          decimal.Decimal     `json:"hold_pct"`
	ReopenFrom       time.Time           `json:"reopen_from"`
	RoundTripFeesPct decimal.NullDecimal `json:"round_trip_fees_pct"`
	BookCostPct      decimal.NullDecimal `json:"book_cost_pct"`
	ReopenCostPct    decimal.NullDecimal `json:"reopen_cost_pct"`
	ReopenPct        decimal.NullDecimal `json:"reopen_pct"`
}

// FundingRecent is what a pair really paid at its latest payments.
type FundingRecent struct {
	Payments []PaidPayment    `json:"payments"`
	Missing  []FundingMissing `json:"missing"`
}

// PaidPayment is one time at which a leg or both were paid, in percent. A leg
// that was not due then is null.
type PaidPayment struct {
	At       time.Time           `json:"at"`
	LongPct  decimal.NullDecimal `json:"long_pct"`
	ShortPct decimal.NullDecimal `json:"short_pct"`
	NetPct   decimal.Decimal     `json:"net_pct"`
}

// MarginPreview is what adding margin to a leg is expected to do, from GET
// /v1/positions/{id}/margin/preview: an estimate, with nothing sent.
type MarginPreview struct {
	Coin                     string              `json:"coin"`
	Amount                   decimal.Decimal     `json:"amount"`
	FreeBalance              decimal.NullDecimal `json:"free_balance"`
	OverFreeBalance          bool                `json:"over_free_balance"`
	LiquidationPrice         decimal.NullDecimal `json:"liquidation_price"`
	DistancePct              decimal.NullDecimal `json:"distance_pct"`
	ExpectedLiquidationPrice decimal.NullDecimal `json:"expected_liquidation_price"`
	ExpectedDistancePct      decimal.NullDecimal `json:"expected_distance_pct"`
	Unknown                  string              `json:"unknown,omitempty"`
}

// ExchangeOrder is one order of a position, from GET /v1/positions/{id}/orders.
type ExchangeOrder struct {
	ClientOrderID    string          `json:"client_order_id,omitempty"`
	ExchangeID       string          `json:"exchange_id"`
	Side             string          `json:"side"`   // "buy" or "sell"
	Leg              string          `json:"leg"`    // "long" or "short"
	Action           string          `json:"action"` // "open" or "close"
	RequestedBaseQty decimal.Decimal `json:"requested_base_qty"`
	FilledBaseQty    decimal.Decimal `json:"filled_base_qty"`
	AveragePrice     decimal.Decimal `json:"average_price"`
	FeeCost          decimal.Decimal `json:"fee_cost"`
	Status           string          `json:"status"`
	CreatedAt        time.Time       `json:"created_at"`
}

// Fill is one execution of an order, as the venue's own trade list reports it.
type Fill struct {
	OrderID     string          `json:"order_id,omitempty"` // empty: an order Gembo did not send
	ExchangeID  string          `json:"exchange_id"`
	TradeID     string          `json:"trade_id"`
	Side        string          `json:"side"`
	Leg         string          `json:"leg"`
	Action      string          `json:"action"`
	Price       decimal.Decimal `json:"price"`
	Qty         decimal.Decimal `json:"qty"` // contracts
	FeeCost     decimal.Decimal `json:"fee_cost"`
	FeeCurrency string          `json:"fee_currency"`
	Liquidity   string          `json:"liquidity"` // "maker", "taker" or "" when not stated
	FilledAt    time.Time       `json:"filled_at"`
}

// LegPnL is what one leg of a position has realized.
type LegPnL struct {
	ExchangeID      string                     `json:"exchange_id"`
	OpenedBaseQty   decimal.Decimal            `json:"opened_base_qty"`
	ClosedBaseQty   decimal.Decimal            `json:"closed_base_qty"`
	EntryPrice      decimal.Decimal            `json:"entry_price"`
	ExitPrice       decimal.Decimal            `json:"exit_price"`
	PricePnL        decimal.Decimal            `json:"price_pnl"`
	Funding         decimal.Decimal            `json:"funding"` // positive = received
	Fees            decimal.Decimal            `json:"fees"`    // positive = paid
	Net             decimal.Decimal            `json:"net"`
	UnconvertedFees map[string]decimal.Decimal `json:"unconverted_fees,omitempty"`
	// Currency is the coin the leg settles in, and its amounts are in.
	Currency string `json:"currency,omitempty"`
}

// LegSlippage is how one leg's opening fills compare with the quote the
// opportunity showed. Positive means worse than the quote.
type LegSlippage struct {
	ExpectedPrice decimal.Decimal `json:"expected_price"`
	FilledPrice   decimal.Decimal `json:"filled_price"`
	SlippagePct   decimal.Decimal `json:"slippage_pct"`
	SlippageCost  decimal.Decimal `json:"slippage_cost"`
}

// ExpectedPnL is what the opportunity snapshot taken at open promised, beside
// what was filled.
type ExpectedPnL struct {
	EntrySpreadPct       decimal.Decimal  `json:"entry_spread_pct"`
	FilledEntrySpreadPct decimal.Decimal  `json:"filled_entry_spread_pct"`
	Long                 LegSlippage      `json:"long"`
	Short                LegSlippage      `json:"short"`
	Funding              *decimal.Decimal `json:"funding,omitempty"` // nil: the snapshot holds no rates
	FundingSettlements   int              `json:"funding_settlements"`
	FundingRecorded      int              `json:"funding_recorded"`
	Fees                 decimal.Decimal  `json:"fees"`
}

// LegPrediction sets what the books predicted for a leg's open orders beside
// what they filled.
type LegPrediction struct {
	BaseQty        decimal.Decimal `json:"base_qty"`
	QuotedPrice    decimal.Decimal `json:"quoted_price"`
	PredictedPrice decimal.Decimal `json:"predicted_price"`
	FilledPrice    decimal.Decimal `json:"filled_price"`
}

// FillPrediction is the predicted and filled prices of a position opened with a
// max impact.
type FillPrediction struct {
	Long  *LegPrediction `json:"long,omitempty"`
	Short *LegPrediction `json:"short,omitempty"`
}

// PositionPnL is a position's realized P&L.
type PositionPnL struct {
	PositionID   string          `json:"position_id"`
	Symbol       string          `json:"symbol"`
	Strategy     ArbitrageType   `json:"strategy"`
	Status       PositionStatus  `json:"status"`
	Currency     string          `json:"currency"`
	Long         LegPnL          `json:"long"`
	Short        LegPnL          `json:"short"`
	PricePnL     decimal.Decimal `json:"price_pnl"`
	Funding      decimal.Decimal `json:"funding"`
	Fees         decimal.Decimal `json:"fees"`
	Net          decimal.Decimal `json:"net"`
	Complete     bool            `json:"complete"`
	Issues       []string        `json:"issues,omitempty"`
	Expected     *ExpectedPnL    `json:"expected,omitempty"`
	ExpectedNote string          `json:"expected_note,omitempty"`
	Predicted    *FillPrediction `json:"predicted,omitempty"`
	ComputedAt   time.Time       `json:"computed_at"`
}

// PnLTotal is the sum of the P&L entries that share a key and a currency.
type PnLTotal struct {
	Key      string          `json:"key,omitempty"`
	Currency string          `json:"currency"`
	PricePnL decimal.Decimal `json:"price_pnl"`
	Funding  decimal.Decimal `json:"funding"`
	Fees     decimal.Decimal `json:"fees"`
	Net      decimal.Decimal `json:"net"`
}

// VenueSlippage is how the opening fills of the legs on one venue compare with
// the quotes of the offers that opened them, in basis points, weighted by what
// the quotes were worth. Positive means worse than the quote.
type VenueSlippage struct {
	Venue      string          `json:"venue"`
	Legs       int             `json:"legs"`
	SlippageBp decimal.Decimal `json:"slippage_bp"`
}

// EntrySpread sets the spread an offer showed at entry beside the spread its
// fills gave: each the mean, in percent, over the positions of one strategy.
type EntrySpread struct {
	Strategy    ArbitrageType   `json:"strategy"`
	Positions   int             `json:"positions"`
	ExpectedPct decimal.Decimal `json:"expected_pct"`
	FilledPct   decimal.Decimal `json:"filled_pct"`
}

// HoldTime is how long closed positions were held, from opening to closing, in
// whole seconds. CloseReason is empty for the figure over all of them.
type HoldTime struct {
	CloseReason string `json:"close_reason,omitempty"`
	Positions   int    `json:"positions"`
	MeanSecs    int64  `json:"mean_secs"`
	MedianSecs  int64  `json:"median_secs"`
	MinSecs     int64  `json:"min_secs"`
	MaxSecs     int64  `json:"max_secs"`
}

// PnLLeftOut names a position that one of a summary's statistics does not count,
// and why.
type PnLLeftOut struct {
	PositionID string `json:"position_id"`
	Reason     string `json:"reason"`
}

// PnLSummary adds up a user's positions by UTC day, venue, strategy and close
// reason.
type PnLSummary struct {
	From          string     `json:"from,omitempty"`
	To            string     `json:"to,omitempty"`
	Total         []PnLTotal `json:"total"`
	ByDay         []PnLTotal `json:"by_day"`
	ByVenue       []PnLTotal `json:"by_venue"`
	ByStrategy    []PnLTotal `json:"by_strategy"`
	ByCloseReason []PnLTotal `json:"by_close_reason"`
	Incomplete    []string   `json:"incomplete,omitempty"`
	NotComputed   []string   `json:"not_computed,omitempty"`

	EntrySlippage     []VenueSlippage `json:"entry_slippage"`
	EntrySpread       []EntrySpread   `json:"entry_spread"`
	EntryLeftOut      []PnLLeftOut    `json:"entry_left_out,omitempty"`
	HoldTime          *HoldTime       `json:"hold_time,omitempty"`
	HoldByCloseReason []HoldTime      `json:"hold_by_close_reason"`
	HoldLeftOut       []PnLLeftOut    `json:"hold_left_out,omitempty"`
}

// ReconcileStatus is the verdict of a comparison with a venue's ledger.
type ReconcileStatus string

const (
	ReconcileMatches    ReconcileStatus = "matches"
	ReconcileDiffers    ReconcileStatus = "differs"
	ReconcileIncomplete ReconcileStatus = "incomplete"
)

// ReconcilePart compares one part of a P&L as Gembo computed it with what the
// venue's ledger says.
type ReconcilePart struct {
	Part       string          `json:"part"`
	Gembo      decimal.Decimal `json:"gembo"`
	Ledger     decimal.Decimal `json:"ledger"`
	Difference decimal.Decimal `json:"difference"` // gembo - ledger
	Tolerance  decimal.Decimal `json:"tolerance"`
	Within     bool            `json:"within"`
}

// LedgerEntry is a row of a venue's own account ledger.
type LedgerEntry struct {
	Key      string          `json:"key"`
	Type     string          `json:"type"`
	Symbol   string          `json:"symbol"`
	Currency string          `json:"currency"`
	Change   decimal.Decimal `json:"change"`
	PricePnL decimal.Decimal `json:"price_pnl"`
	Funding  decimal.Decimal `json:"funding"`
	Fee      decimal.Decimal `json:"fee"`
	OrderID  string          `json:"order_id,omitempty"`
	TradeID  string          `json:"trade_id,omitempty"`
	At       time.Time       `json:"at"`
}

// MatchedEntry is a ledger row that belongs to a position, and how it was
// matched to it.
type MatchedEntry struct {
	LedgerEntry
	MatchedBy string `json:"matched_by"`
	Leg       string `json:"leg"`
}

// LegReconciliation is one leg of a position against its venue's ledger.
type LegReconciliation struct {
	Leg        string          `json:"leg"`
	ExchangeID string          `json:"exchange_id"`
	Currency   string          `json:"currency"`
	Entries    int             `json:"entries"`
	Parts      []ReconcilePart `json:"parts"`
}

// PositionReconciliation compares a position's P&L with the venues' ledgers.
type PositionReconciliation struct {
	PositionID string              `json:"position_id"`
	Symbol     string              `json:"symbol"`
	Status     ReconcileStatus     `json:"status"`
	Currency   string              `json:"currency"`
	Legs       []LegReconciliation `json:"legs"`
	Net        ReconcilePart       `json:"net"`
	Issues     []string            `json:"issues,omitempty"`
	Notes      []string            `json:"notes,omitempty"`
	Entries    []MatchedEntry      `json:"entries"`
	ComputedAt time.Time           `json:"computed_at"`
}

// EquitySnapshot is the balance of one credential at a point in time.
type EquitySnapshot struct {
	TakenAt time.Time       `json:"taken_at"`
	Total   decimal.Decimal `json:"total"`
}

// AccountReconciliation compares the change of one credential's equity over a
// period with the P&L of the positions that traded on it.
type AccountReconciliation struct {
	CredentialID   string          `json:"credential_id"`
	ExchangeID     string          `json:"exchange_id"`
	Currency       string          `json:"currency"`
	From           *EquitySnapshot `json:"from,omitempty"`
	To             *EquitySnapshot `json:"to,omitempty"`
	EquityChange   decimal.Decimal `json:"equity_change"`
	PositionNet    decimal.Decimal `json:"position_net"`
	Moved          decimal.Decimal `json:"moved"`
	Unowned        decimal.Decimal `json:"unowned"`
	Unexplained    decimal.Decimal `json:"unexplained"`
	Tolerance      decimal.Decimal `json:"tolerance"`
	Status         ReconcileStatus `json:"status"`
	Issues         []string        `json:"issues,omitempty"`
	UnownedEntries []LedgerEntry   `json:"unowned_entries"`
	MovedEntries   []MovedEntry    `json:"moved_entries"`
}

// MovedEntry is a ledger row that is a deposit, withdrawal or transfer.
type MovedEntry struct {
	LedgerEntry
	Kind string `json:"kind"`
}

// LedgerReconciliation is the whole report for a period: every credential that
// traded, and every position that does not match its ledger.
type LedgerReconciliation struct {
	From       string                   `json:"from,omitempty"`
	To         string                   `json:"to,omitempty"`
	Accounts   []AccountReconciliation  `json:"accounts"`
	Positions  []PositionReconciliation `json:"positions"`
	Matching   int                      `json:"matching"`
	Differing  int                      `json:"differing"`
	Incomplete int                      `json:"incomplete"`
	ComputedAt time.Time                `json:"computed_at"`
}

// Credential is a stored exchange account as GET /v1/account/credentials serves
// it. The API serves no secret: api_key is masked down to its last four
// characters, and the secret and passphrase are never in a reply.
type Credential struct {
	ID         string    `json:"id"`
	ExchangeID string    `json:"exchange_id"`
	Title      string    `json:"title"`
	APIKey     string    `json:"api_key"`
	IsDefault  bool      `json:"is_default"`
	CreatedAt  time.Time `json:"created_at"`

	VenueAccountID string    `json:"venue_account_id"`
	Check          *KeyCheck `json:"check"`
}

// How a check of a key ended, and who said a fact of an account.
const (
	KeyCheckOK        = "ok"
	KeyCheckNotStated = "not_stated"
	FactStated        = "stated"
)

// KeyCheck is what a venue last said of a key. A permission it does not state is
// null.
type KeyCheck struct {
	Status       string     `json:"status"`
	Reason       string     `json:"reason,omitempty"`
	Read         *bool      `json:"read"`
	Trade        *bool      `json:"trade"`
	MoveWallets  *bool      `json:"move_wallets"`
	MoveAccounts *bool      `json:"move_accounts"`
	Withdraw     *bool      `json:"withdraw"`
	IPRestricted *bool      `json:"ip_restricted"`
	ExpiresAt    *time.Time `json:"expires_at"`
	Warnings     []string   `json:"warnings"`
}

// VenueAccount is an account at a venue, from GET /v1/account/venue-accounts.
type VenueAccount struct {
	ID           string              `json:"id"`
	ExchangeID   string              `json:"exchange_id"`
	VenueUID     string              `json:"venue_uid"` // masked
	Label        string              `json:"label"`
	Kind         string              `json:"kind"`
	KindSource   string              `json:"kind_source"`
	ParentUID    string              `json:"parent_uid"`
	ParentSource string              `json:"parent_source"`
	Credentials  []AccountCredential `json:"credentials"`
	ReadKeys     []VenueKey          `json:"read_keys"`
	Capabilities []Capability        `json:"capabilities"`
	TransferKey  *TransferKey        `json:"transfer_key"`
	VenueName    string              `json:"venue_name"` // shortened
}

// AccountCredential is a trading credential of an account.
type AccountCredential struct {
	ID    string    `json:"id"`
	Title string    `json:"title"`
	Check *KeyCheck `json:"check"`
}

// VenueKey is a read-only key of an account.
type VenueKey struct {
	ID        string    `json:"id"`
	AccountID string    `json:"account_id"`
	Title     string    `json:"title"`
	APIKey    string    `json:"api_key"` // masked
	Check     *KeyCheck `json:"check"`
}

// Capability is one thing that can be done with an account, or why not.
type Capability struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	KeyAllows *bool  `json:"key_allows"`
	Reason    string `json:"reason,omitempty"`
	Enable    string `json:"enable,omitempty"`
}

// Wallets is every wallet of the user, from GET /v1/wallets.
type Wallets struct {
	Accounts []AccountWallets `json:"accounts"`
	Totals   []CoinTotal      `json:"totals"`
	Complete bool             `json:"complete"`
	Missing  []string         `json:"missing"`
}

// AccountWallets is the wallets of one account.
type AccountWallets struct {
	ExchangeID string       `json:"exchange_id"`
	Label      string       `json:"label"`
	VenueUID   string       `json:"venue_uid"`
	Wallets    []WalletView `json:"wallets"`
}

// Wallet is one wallet as it was last read.
type Wallet struct {
	Name    string         `json:"name"`
	Amounts []WalletAmount `json:"amounts"`
	ReadAt  *time.Time     `json:"read_at"`
	Problem string         `json:"problem,omitempty"`
}

// WalletView is a wallet, and whether its amounts can be relied on.
type WalletView struct {
	Wallet
	Known bool `json:"known"`
}

// WalletAmount is what a wallet holds of a coin.
type WalletAmount struct {
	Coin  string              `json:"coin"`
	Total decimal.Decimal     `json:"total"`
	Free  decimal.NullDecimal `json:"free"`
}

// CoinTotal is what the known wallets hold of a coin.
type CoinTotal struct {
	Coin  string              `json:"coin"`
	Total decimal.Decimal     `json:"total"`
	Free  decimal.NullDecimal `json:"free"`
}

// ActivityList is everything that changed the accounts' balances from the first
// day to the last, from GET /v1/wallets/activity.
type ActivityList struct {
	From string        `json:"from"`
	To   string        `json:"to"`
	Rows []Activity    `json:"rows"`
	More bool          `json:"more"`
	Gaps []ActivityGap `json:"gaps"`
}

// ActivityKind is what a row of the activity list is.
type ActivityKind string

const (
	ActivityDeposit    ActivityKind = "deposit"
	ActivityWithdrawal ActivityKind = "withdrawal"
	ActivityWallet     ActivityKind = "wallet"
	ActivityAccount    ActivityKind = "account"
	ActivityTrading    ActivityKind = "trading"
)

// MoveOrigin is where a move came from.
type MoveOrigin string

const OriginExchange MoveOrigin = "exchange"

// Activity is one row: a move of money, or a day's trading on an account.
type Activity struct {
	ID              string              `json:"id,omitempty"`
	Kind            ActivityKind        `json:"kind"`
	At              time.Time           `json:"at"`
	Coin            string              `json:"coin"`
	Amount          decimal.Decimal     `json:"amount"`
	ValueUSD        decimal.NullDecimal `json:"value_usd"`
	From            *ActivityEnd        `json:"from"`
	To              *ActivityEnd        `json:"to"`
	Fee             decimal.NullDecimal `json:"fee"`
	FeeCoin         string              `json:"fee_coin,omitempty"`
	Status          string              `json:"status"`
	Origin          MoveOrigin          `json:"origin,omitempty"`
	Purpose         string              `json:"purpose,omitempty"`
	Movements       []Movement          `json:"movements,omitempty"`
	TransferID      string              `json:"transfer_id,omitempty"`
	PossibleMatches []string            `json:"possible_matches,omitempty"`
	Trading         *TradingDay         `json:"trading,omitempty"`
}

// TransferEnd is an account, and one of its wallets or "" for any, at one end of
// a transfer or of a step (issue #382).
type TransferEnd struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	Wallet     string `json:"wallet"`
}

// TransferStep is one action the operator takes at a venue.
type TransferStep struct {
	N           int         `json:"n"`
	Kind        string      `json:"kind"`
	From        TransferEnd `json:"from"`
	To          TransferEnd `json:"to"`
	NetworkName string      `json:"network_name"`
	Chain       string      `json:"chain"`
	Contract    string      `json:"contract"`
	Address     string      `json:"address"`
	Tag         string      `json:"tag"`
	NeedsTag    bool        `json:"needs_tag"`
	Instruction string      `json:"instruction"`
	Followed    bool        `json:"followed"`
	Status      string      `json:"status"`
	MovementIDs []string    `json:"movement_ids"`
}

// Transfer is a move the operator told Gembo about, followed until it arrives.
type Transfer struct {
	ID             string              `json:"id"`
	Coin           string              `json:"coin"`
	Amount         decimal.Decimal     `json:"amount"`
	Origin         MoveOrigin          `json:"origin"`
	Purpose        string              `json:"purpose"`
	Status         string              `json:"status"`
	PlannedFee     decimal.NullDecimal `json:"planned_fee"`
	PlannedArrives decimal.NullDecimal `json:"planned_arrives"`
	ActualFee      decimal.NullDecimal `json:"actual_fee"`
	Arrived        decimal.NullDecimal `json:"arrived"`
	Proof          string              `json:"proof"`
	Notes          []string            `json:"notes"`
	Candidates     []string            `json:"candidates"`
	Steps          []TransferStep      `json:"steps"`
	CreatedAt      time.Time           `json:"created_at"`
	ExpiresAt      time.Time           `json:"expires_at"`
	SentAt         *time.Time          `json:"sent_at"`
	CreditedAt     *time.Time          `json:"credited_at"`
	Send           *Send               `json:"send,omitempty"`
}

// TransferView is a transfer as the API serves it, from GET /v1/transfers.
type TransferView struct {
	Transfer
	FromName  string     `json:"from_name"`
	ToName    string     `json:"to_name"`
	Movements []Movement `json:"movements"`
	Calls     []MoveCall `json:"calls"`
	Digest    string     `json:"digest"`
}

// PlanEnd is one end of a plan.
type PlanEnd struct {
	AccountID string `json:"account_id"`
	Name      string `json:"name"`
}

// AccountAfter is what one account holds before and after a planned move.
type AccountAfter struct {
	Name      string              `json:"name"`
	Held      decimal.NullDecimal `json:"held"`
	After     decimal.NullDecimal `json:"after"`
	Need      decimal.NullDecimal `json:"need"`
	InTransit decimal.Decimal     `json:"in_transit"`
	Short     bool                `json:"short"`
	Notes     []string            `json:"notes"`
}

// Plan is how a move is made by hand, or why it cannot be planned, from GET
// /v1/transfers/plan.
type Plan struct {
	Coin        string              `json:"coin"`
	Amount      decimal.Decimal     `json:"amount"`
	From        PlanEnd             `json:"from"`
	To          PlanEnd             `json:"to"`
	Possible    bool                `json:"possible"`
	Blockers    []string            `json:"blockers"`
	Warnings    []string            `json:"warnings"`
	NetworkName string              `json:"network_name"`
	Fee         decimal.NullDecimal `json:"fee"`
	Arrives     decimal.NullDecimal `json:"arrives"`
	Steps       []TransferStep      `json:"steps"`
	After       []AccountAfter      `json:"after"`
}

// RebalanceSettings is how a user wants one coin spread over venues.
type RebalanceSettings struct {
	Coin         string                     `json:"coin"`
	Targets      map[string]decimal.Decimal `json:"targets"`
	BufferAmount decimal.Decimal            `json:"buffer_amount"`
	BufferPct    decimal.Decimal            `json:"buffer_pct"`
	DriftPct     decimal.Decimal            `json:"drift_pct"`
	DriftAmount  decimal.Decimal            `json:"drift_amount"`
}

// RebalanceVenue is one targeted venue of a report.
type RebalanceVenue struct {
	ExchangeID string              `json:"exchange_id"`
	TargetPct  decimal.Decimal     `json:"target_pct"`
	Held       decimal.NullDecimal `json:"held"`
	Free       decimal.NullDecimal `json:"free"`
	Need       decimal.NullDecimal `json:"need"`
	InTransit  decimal.Decimal     `json:"in_transit"`
	Target     decimal.NullDecimal `json:"target"`
	Gap        decimal.NullDecimal `json:"gap"`
	Drifted    bool                `json:"drifted"`
	Short      bool                `json:"short"`
}

// Report is one coin's rebalance report.
type Report struct {
	Coin     string              `json:"coin"`
	Total    decimal.NullDecimal `json:"total"`
	Venues   []RebalanceVenue    `json:"venues"`
	Complete bool                `json:"complete"`
	Problems []string            `json:"problems"`
	Warnings []string            `json:"warnings"`
}

// RebalanceEnd is one end of a suggested move.
type RebalanceEnd struct {
	AccountID string `json:"account_id"`
	Name      string `json:"name"`
}

// Move is a move that would close a gap.
type Move struct {
	From   RebalanceEnd    `json:"from"`
	To     RebalanceEnd    `json:"to"`
	Amount decimal.Decimal `json:"amount"`
}

// SuggestedMove is a suggested move, and how it would be made now.
type SuggestedMove struct {
	Move
	NetworkName string              `json:"network_name"`
	Fee         decimal.NullDecimal `json:"fee"`
	Possible    bool                `json:"possible"`
	Blockers    []string            `json:"blockers"`
}

// RebalanceReport is one coin's settings, report and suggested moves, from GET
// /v1/rebalance.
type RebalanceReport struct {
	Settings RebalanceSettings `json:"settings"`
	Report   Report            `json:"report"`
	Moves    []SuggestedMove   `json:"moves"`
}

// ActivityEnd is one side of a move.
type ActivityEnd struct {
	AccountID  string `json:"account_id"`
	ExchangeID string `json:"exchange_id"`
	Wallet     string `json:"wallet,omitempty"`
}

// Movement is a venue's own record of one side of a move.
type Movement struct {
	ID         string          `json:"id"`
	AccountID  string          `json:"account_id"`
	ExchangeID string          `json:"exchange_id"`
	Kind       string          `json:"kind"`
	Coin       string          `json:"coin"`
	Amount     decimal.Decimal `json:"amount"`
	Status     string          `json:"status"`
	At         time.Time       `json:"at"`
	Chain      string          `json:"chain,omitempty"`
	TxID       string          `json:"tx_id,omitempty"`
}

// TradingDay is what one account's ledger says trading did in a coin on a day.
type TradingDay struct {
	AccountID    string          `json:"account_id,omitempty"`
	CredentialID string          `json:"credential_id,omitempty"`
	ExchangeID   string          `json:"exchange_id"`
	Day          string          `json:"day"`
	PricePnL     decimal.Decimal `json:"price_pnl"`
	Funding      decimal.Decimal `json:"funding"`
	Fee          decimal.Decimal `json:"fee"`
	Other        decimal.Decimal `json:"other"`
	Whole        bool            `json:"whole"`
}

// ActivityGap is a period that was not read whole.
type ActivityGap struct {
	AccountID    string         `json:"account_id,omitempty"`
	CredentialID string         `json:"credential_id,omitempty"`
	ExchangeID   string         `json:"exchange_id"`
	Sources      []ActivityKind `json:"sources"`
	From         time.Time      `json:"from"`
	To           time.Time      `json:"to"`
	Reason       string         `json:"reason,omitempty"`
}

// Networks is how coins can go between venues, from GET /v1/wallets/networks.
type Networks struct {
	Routes []Route         `json:"routes"`
	Venues []VenueNetworks `json:"venues"`
}

// Route is one way for a coin from a venue to another.
type Route struct {
	Coin        string              `json:"coin"`
	From        string              `json:"from"`
	To          string              `json:"to"`
	NetworkName string              `json:"network_name"`
	Open        bool                `json:"open"`
	Reasons     []string            `json:"reasons"`
	Fee         decimal.NullDecimal `json:"fee"`
	FeeRate     decimal.NullDecimal `json:"fee_rate"`
	Min         decimal.NullDecimal `json:"min"`
	NeedsTag    bool                `json:"needs_tag"`
	Chosen      bool                `json:"chosen"`
	Note        string              `json:"note,omitempty"`
}

// VenueNetworks is the networks of one venue.
type VenueNetworks struct {
	ExchangeID string         `json:"exchange_id"`
	ReadAt     *time.Time     `json:"read_at"`
	Networks   []VenueNetwork `json:"networks"`
}

// CoinNetwork is a network as a venue states it.
type CoinNetwork struct {
	Coin  string `json:"coin"`
	Chain string `json:"chain"`
}

// VenueNetwork is a network, and why Gembo does not know it when it does not.
type VenueNetwork struct {
	CoinNetwork
	Unknown string `json:"unknown"`
}

// AccountAddresses is the deposit addresses of an account, from GET
// /v1/wallets/addresses.
type AccountAddresses struct {
	ExchangeID string        `json:"exchange_id"`
	Label      string        `json:"label"`
	VenueUID   string        `json:"venue_uid"`
	Addresses  []AddressView `json:"addresses"`
	ReadAt     *time.Time    `json:"read_at"`
	Problem    string        `json:"problem"`
}

// DepositAddress is an address as a venue states it.
type DepositAddress struct {
	Coin    string `json:"coin"`
	Chain   string `json:"chain"`
	Address string `json:"address"`
	Tag     string `json:"tag,omitempty"`
}

// AddressView is an address with the network it was found to be on, or why none.
type AddressView struct {
	DepositAddress
	NetworkName string `json:"network_name"`
	Unknown     string `json:"unknown"`
}

// Balance is what one credential holds of one currency, as account-data-collector
// last stored it, from GET /v1/balances. It is not a read of the venue made now.
type Balance struct {
	CredentialID string          `json:"credential_id"`
	ExchangeID   string          `json:"exchange_id"`
	Currency     string          `json:"currency"`
	Free         decimal.Decimal `json:"free"`
	Used         decimal.Decimal `json:"used"`
	Total        decimal.Decimal `json:"total"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// FundingPayment is one funding payment of a position, from
// GET /v1/positions/{id}/funding. Rate is a fraction (0.0001 is 0.01%) and
// Payment is positive when it was received.
type FundingPayment struct {
	ExchangeID string          `json:"exchange_id"`
	Leg        string          `json:"leg"` // "long" or "short"
	Symbol     string          `json:"symbol"`
	Rate       decimal.Decimal `json:"rate"`
	Payment    decimal.Decimal `json:"payment"`
	FundedAt   time.Time       `json:"funded_at"`
}

// QuoteTimes says when the quote behind one side of an opportunity was made and
// when it reached Gembo.
type QuoteTimes struct {
	SourceTime time.Time `json:"source_time"`
	ReceivedAt time.Time `json:"received_at"`
}

// ArbitrageLeg is one side of a funding opportunity. The rates are fractions
// (0.0001 is 0.01%), the fee is in percent.
type ArbitrageLeg struct {
	ExchangeID       string          `json:"exchange_id"`
	FundingRate      decimal.Decimal `json:"funding_rate"`
	IntervalHours    int             `json:"interval_hours"`
	NextFundingAt    time.Time       `json:"next_funding_at"`
	Bid              decimal.Decimal `json:"bid"`
	Ask              decimal.Decimal `json:"ask"`
	MarkPrice        decimal.Decimal `json:"mark_price"`
	TakerFeePct      decimal.Decimal `json:"taker_fee_pct"`
	Quote            QuoteTimes      `json:"quote"`
	FundingFetchedAt time.Time       `json:"funding_fetched_at"`
}

// ArbitrageFees are a funding opportunity's fees and what they leave of its
// APR. All are in percent.
type ArbitrageFees struct {
	RoundTripFeesPct decimal.Decimal `json:"round_trip_fees_pct"`
	NetAPRAfterFees  decimal.Decimal `json:"net_apr_after_fees"`
}

// NextPaymentInfo is the next funding payment across both legs. Despite its name
// PaymentPct is a fraction, like Rate: 0.0001 is 0.01% of the position's size.
type NextPaymentInfo struct {
	ExchangeID    string          `json:"exchange_id"` // "both" when the legs settle together
	Side          string          `json:"side"`
	PaymentPct    decimal.Decimal `json:"payment_pct"`
	At            time.Time       `json:"at"`
	TimeUntilSecs int64           `json:"time_until_secs"`
}

// FundingMissingReason says why a leg's stored funding history does not cover a
// window.
type FundingMissingReason string

const (
	FundingNoHistory              FundingMissingReason = "no_history"
	FundingListedAfterWindowStart FundingMissingReason = "listed_after_window_start"
	FundingGap                    FundingMissingReason = "gap"
	FundingNotYetBackfilled       FundingMissingReason = "not_yet_backfilled"
)

// FundingMissing is a leg whose history does not cover a window, and why.
type FundingMissing struct {
	ExchangeID string               `json:"exchange_id"`
	Side       string               `json:"side"` // "long" or "short"
	Reason     FundingMissingReason `json:"reason"`
}

// FundingWindow says whether the stored history of both legs covers a window.
type FundingWindow struct {
	Complete bool             `json:"complete"`
	Missing  []FundingMissing `json:"missing"`
}

// FundingPaid is what a funding pair has actually paid, in its current
// direction. A value over a window that is not complete is null. The APRs are in
// percent. AgainstBuckets7d is how many of the Buckets7d 8-hour periods of the
// last 7 days the pair paid the wrong way in.
type FundingPaid struct {
	PaidAPR24h       decimal.NullDecimal `json:"paid_apr_24h"`
	PaidAPR7d        decimal.NullDecimal `json:"paid_apr_7d"`
	Window24h        FundingWindow       `json:"window_24h"`
	Window7d         FundingWindow       `json:"window_7d"`
	AgainstBuckets7d *int                `json:"against_buckets_7d"`
	Buckets7d        *int                `json:"buckets_7d"`
	CurrentVsPaid7d  decimal.NullDecimal `json:"current_vs_paid_7d"` // apr over PaidAPR7d
}

// FundingRange24h is what a pair paid, net, per 8 hours over the last day, as
// fractions, beside the net rate it has now. The three are null when the stored
// history does not cover them, and Missing says why.
type FundingRange24h struct {
	MinRate8h     decimal.NullDecimal `json:"min_rate_8h"`
	MaxRate8h     decimal.NullDecimal `json:"max_rate_8h"`
	MeanRate8h    decimal.NullDecimal `json:"mean_rate_8h"`
	CurrentRate8h decimal.Decimal     `json:"current_rate_8h"`
	Missing       []FundingMissing    `json:"missing"`
}

// FundingArbitrage is a funding opportunity: long where the funding rate is
// lower, short where it is higher.
type FundingArbitrage struct {
	Long       ArbitrageLeg    `json:"long"`
	Short      ArbitrageLeg    `json:"short"`
	NetRate8h  decimal.Decimal `json:"net_rate_8h"` // a fraction
	APR        decimal.Decimal `json:"apr"`         // percent
	OpenSpread decimal.Decimal `json:"open_spread"` // percent
	// What closing right now would cost (issue #236), at the same quotes as
	// OpenSpread. ExitSpread is in percent and positive is a cost: the unit of a
	// spread position's target and stop-loss. BookRoundTripPct is OpenSpread less
	// it, so never positive. The API works both out and gembo only shows them;
	// both are null for an offer from before they were served.
	ExitSpread       decimal.NullDecimal `json:"exit_spread"`
	BookRoundTripPct decimal.NullDecimal `json:"book_round_trip_pct"`
	// What the books hold at the touch for both legs, in USD, going in and
	// coming out; null where a size is unknown.
	EntryTopUSD decimal.NullDecimal `json:"entry_top_usd"`
	ExitTopUSD  decimal.NullDecimal `json:"exit_top_usd"`
	Fees        ArbitrageFees       `json:"fees"`
	NextPayment NextPaymentInfo     `json:"next_payment"`
	History     *FundingPaid        `json:"history,omitempty"`
	Timing      *FundingTiming      `json:"timing,omitempty"`
	Recommended bool                `json:"recommended"`
}

// SpreadArbitrageFees are a spread opportunity's taker fees, in percent.
type SpreadArbitrageFees struct {
	RoundTripFeesPct decimal.Decimal `json:"round_trip_fees_pct"`
}

// SpreadArbitrage is a spread opportunity: buy where the ask is lower, sell
// where the bid is higher. All its percentages are in percent.
type SpreadArbitrage struct {
	BuyExchangeID  string          `json:"buy_exchange_id"`
	SellExchangeID string          `json:"sell_exchange_id"`
	BuyAsk         decimal.Decimal `json:"buy_ask"`
	SellBid        decimal.Decimal `json:"sell_bid"`
	BuyBid         decimal.Decimal `json:"buy_bid"`  // closing sells here, at this bid
	SellAsk        decimal.Decimal `json:"sell_ask"` // and buys back here, at this ask
	BuyQuote       QuoteTimes      `json:"buy_quote"`
	SellQuote      QuoteTimes      `json:"sell_quote"`
	SpreadPct      decimal.Decimal `json:"spread_pct"`
	// As on FundingArbitrage: the exit spread, positive a cost, and the book
	// round trip, never positive; null from before they were served.
	ExitSpreadPct    decimal.NullDecimal `json:"exit_spread_pct"`
	BookRoundTripPct decimal.NullDecimal `json:"book_round_trip_pct"`
	EntryTopUSD      decimal.NullDecimal `json:"entry_top_usd"` // as FundingArbitrage's
	ExitTopUSD       decimal.NullDecimal `json:"exit_top_usd"`
	Fees             SpreadArbitrageFees `json:"fees"`
	NetSpreadPct     decimal.Decimal     `json:"net_spread_pct"`
}

// The codes the API refuses an open with for its offer. It stores nothing then.
const (
	CodeOfferGone        = "offer_gone"
	CodeOfferUnavailable = "offer_unavailable"
	CodeOfferStale       = "offer_stale"
	CodeEdgeBelowMinimum = "edge_below_minimum"
)

// EnterWhen is the "enter" of a POST /v1/deals that arms a deal, to be opened
// once its conditions are met.
const EnterWhen = "when"

// EnterNow is the "enter" of a POST /v1/deals that opens in the same request.
const EnterNow = "now"

// Arbitrage is one opportunity, from GET /v1/arbitrage/funding or /spread. One
// of Funding and Spread is set, by the route.
type Arbitrage struct {
	Type      ArbitrageType     `json:"type"`
	Symbol    string            `json:"symbol"`
	Funding   *FundingArbitrage `json:"funding,omitempty"`
	Spread    *SpreadArbitrage  `json:"spread,omitempty"`
	UpdatedAt time.Time         `json:"updated_at"`
	// The opportunity's identity, the same across recomputes, and a hash of its
	// terms as they are here. An open sends both back.
	Key     string `json:"key"`
	Version string `json:"version"`
}

// TradingStatus says whether a contract is an ordinary, trading one, as its
// venue reports it. An empty one is unknown.
type TradingStatus string

// TradingStatusTrading is the only status an opportunity is built on.
const TradingStatusTrading TradingStatus = "trading"

// Market is a contract an exchange lists, from the markets routes. The fees are
// fractions (0.00055 is 0.055%). A size or a limit of zero is one the venue did
// not report.
type Market struct {
	ExchangeID    string          `json:"exchange_id"`
	Symbol        string          `json:"symbol"`
	SettleAsset   string          `json:"settle_asset"`
	MarketType    string          `json:"market_type"`
	TradingStatus TradingStatus   `json:"trading_status"`
	NativeStatus  string          `json:"native_status"`
	NativeID      string          `json:"native_id"`
	AssetClass    string          `json:"asset_class"`
	ListedAt      time.Time       `json:"listed_at"`
	TakerFee      decimal.Decimal `json:"taker_fee"`
	MakerFee      decimal.Decimal `json:"maker_fee"`
	ContractSize  decimal.Decimal `json:"contract_size"`
	MinAmount     decimal.Decimal `json:"min_amount"`  // contracts
	AmountStep    decimal.Decimal `json:"amount_step"` // contracts
	MinCost       decimal.Decimal `json:"min_cost"`
	MinNotional   decimal.Decimal `json:"min_notional"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// Ticker is a price snapshot of one contract on one exchange.
type Ticker struct {
	ExchangeID      string              `json:"exchange_id"`
	Symbol          string              `json:"symbol"`
	Price           decimal.Decimal     `json:"price"` // last traded
	Bid             decimal.Decimal     `json:"bid"`
	Ask             decimal.Decimal     `json:"ask"`
	BidQty          decimal.NullDecimal `json:"bid_qty"` // base units at the bid; null where unknown
	AskQty          decimal.NullDecimal `json:"ask_qty"`
	High24h         decimal.Decimal     `json:"high_24h"`
	Low24h          decimal.Decimal     `json:"low_24h"`
	Volume24h       decimal.Decimal     `json:"volume_24h"`
	Change24h       decimal.NullDecimal `json:"change_24h"` // percent; null where not verified
	SourceTime      time.Time           `json:"source_time"`
	QuoteReceivedAt time.Time           `json:"quote_received_at"`
}

// TickerView is a ticker as the ticker routes serve it, with the API's judgement
// of its quote.
type TickerView struct {
	Ticker
	AgeMs         int64  `json:"age_ms"` // since source_time; 0 without one
	Stale         bool   `json:"stale"`
	Valid         bool   `json:"valid"`
	InvalidReason string `json:"invalid_reason,omitempty"`
}

// TickerRow is one symbol's tickers on every exchange, from GET /v1/tickers.
type TickerRow struct {
	Symbol  string       `json:"symbol"`
	Tickers []TickerView `json:"tickers"`
}

// FundingRate is a perpetual's funding rate. The rates are fractions.
type FundingRate struct {
	ExchangeID          string          `json:"exchange_id"`
	Symbol              string          `json:"symbol"`
	Rate                decimal.Decimal `json:"rate"`
	NextFundingTime     time.Time       `json:"next_funding_time"`
	IntervalHours       int             `json:"interval_hours"` // 0: the venue did not say
	MarkPrice           decimal.Decimal `json:"mark_price"`
	IndexPrice          decimal.Decimal `json:"index_price"`
	NextFundingRate     decimal.Decimal `json:"next_funding_rate"`
	PreviousFundingRate decimal.Decimal `json:"previous_funding_rate"`
	UpdatedAt           time.Time       `json:"updated_at"`
	FetchedAt           time.Time       `json:"fetched_at"`
}

// FundingRateView is a funding rate as the funding routes serve it, with its age.
type FundingRateView struct {
	FundingRate
	AgeMs int64 `json:"age_ms"` // since it was fetched
	Stale bool  `json:"stale"`
}

// RowKindFunding is the kind of a simulation row that is a funding time.
const RowKindFunding = "funding"

// SimulationEvent is what one leg does in a row of a funding simulation.
type SimulationEvent struct {
	ExchangeID string          `json:"exchange_id"`
	Side       string          `json:"side"`
	PnlUsd     decimal.Decimal `json:"pnl_usd"`
}

// SimulationRow is the opening, one funding time or the closing of a simulated
// position. PnlPct is a fraction despite its name.
type SimulationRow struct {
	Kind          string            `json:"kind"`
	Label         string            `json:"label"`
	PnlUsd        decimal.Decimal   `json:"pnl_usd"`
	CumulativeUsd decimal.Decimal   `json:"cumulative_usd"`
	At            *time.Time        `json:"at,omitempty"`
	Events        []SimulationEvent `json:"events"`
	Avoidable     bool              `json:"avoidable"` // closing before it would have paid more
}

// LoopSimulation is a simulated position from its opening to its closing.
// NetPnlPct is a fraction despite its name: -0.001 is -0.1% of the size. It has
// no rows and no net when the costs are unknown.
type LoopSimulation struct {
	DurationHours decimal.Decimal     `json:"duration_hours"`
	Rows          []SimulationRow     `json:"rows"`
	NetPnlPct     decimal.NullDecimal `json:"net_pnl_pct"`
	NetPnlUsd     decimal.NullDecimal `json:"net_pnl_usd"`
}

// DepthFill is what a market order of a size would take from one side of a book
// (issue #176). Its figures are null when the levels read do not hold the size;
// its impact is then more than ImpactOverPct. Percentages are in percent.
type DepthFill struct {
	AvgPrice      decimal.NullDecimal `json:"avg_price"`
	ImpactPct     decimal.NullDecimal `json:"impact_pct"`
	Exhausted     bool                `json:"exhausted"`
	ImpactOverPct decimal.NullDecimal `json:"impact_over_pct"`
}

// LegDepth is what one leg's book says.
type LegDepth struct {
	ExchangeID string    `json:"exchange_id"`
	In         DepthFill `json:"in"`
	Out        DepthFill `json:"out"`
	AgeMs      int64     `json:"age_ms"` // since the venue's time on the book
}

// PairDepth is one size walked in and out of both legs' books.
type PairDepth struct {
	Quantity       decimal.Decimal     `json:"quantity"` // base units
	Long           LegDepth            `json:"long"`
	Short          LegDepth            `json:"short"`
	EntrySpreadPct decimal.NullDecimal `json:"entry_spread_pct"` // a gain is positive
	ExitSpreadPct  decimal.NullDecimal `json:"exit_spread_pct"`
}

// DepthIssue is one reason a depth, or the costs that need it, is missing.
type DepthIssue struct {
	ExchangeID string `json:"exchange_id"`
	Side       string `json:"side"`
	Message    string `json:"message"`
}

// The codes of the preflight's warnings about thin books. Neither changes
// can_open.
const (
	WarningThinDepth      = "thin_depth"
	WarningDepthExhausted = "depth_exhausted"
)

// SimulationResult is what POST /v1/arbitrage/funding/simulate computes.
type SimulationResult struct {
	ActualPositionSize decimal.Decimal     `json:"actual_position_size"`
	Quantity           decimal.Decimal     `json:"quantity"`
	Contracts          decimal.Decimal     `json:"contracts"`
	EntryCost          decimal.NullDecimal `json:"entry_cost"` // null: the books could not say
	ExitCost           decimal.NullDecimal `json:"exit_cost"`
	TotalCost          decimal.NullDecimal `json:"total_cost"`
	EntryDepthCost     decimal.NullDecimal `json:"entry_depth_cost"` // of the entry cost, what the books add
	ExitDepthCost      decimal.NullDecimal `json:"exit_depth_cost"`
	Depth              *PairDepth          `json:"depth"`
	DepthIssues        []DepthIssue        `json:"depth_issues"`
	Funding8h          decimal.Decimal     `json:"funding_8h"`
	FundingHold        decimal.Decimal     `json:"funding_hold"`
	HoldHours          decimal.Decimal     `json:"hold_hours"`
	BreakevenHours     decimal.NullDecimal `json:"breakeven_hours"` // -1: never
	NextPnL            decimal.Decimal     `json:"next_pnl"`
	OpenSpreadPct      decimal.Decimal     `json:"open_spread_pct"` // percent
	FundingRange24h    FundingRange24h     `json:"funding_range_24h"`
	CleanLoop          LoopSimulation      `json:"clean_loop"`
	HoldSimulation     LoopSimulation      `json:"hold_simulation"`
	// Set only for a later entry: HoldSimulation opens at EnterAt, and EnterNow is
	// the same trade opened now and closed at the same time.
	EnterAt        *time.Time          `json:"enter_at,omitempty"`
	EnterNow       *LoopSimulation     `json:"enter_now,omitempty"`
	WaitingGainUsd decimal.NullDecimal `json:"waiting_gain_usd"`
	RecentPayments FundingRecent       `json:"recent_payments"`
}

// SpreadSimulationResult is what POST /v1/arbitrage/spread/simulate computes.
// Its percentages are in percent.
type SpreadSimulationResult struct {
	PositionSize       decimal.Decimal     `json:"position_size"`
	EntrySpreadPct     decimal.Decimal     `json:"entry_spread_pct"`
	TargetSpreadPct    decimal.Decimal     `json:"target_spread_pct"`
	SpreadCapturePct   decimal.Decimal     `json:"spread_capture_pct"`
	EntryCost          decimal.NullDecimal `json:"entry_cost"` // null: the books could not say
	ExitCost           decimal.NullDecimal `json:"exit_cost"`
	TotalCost          decimal.NullDecimal `json:"total_cost"`
	EntryDepthCost     decimal.NullDecimal `json:"entry_depth_cost"`
	ExitDepthCost      decimal.NullDecimal `json:"exit_depth_cost"`
	Depth              *PairDepth          `json:"depth"`
	DepthIssues        []DepthIssue        `json:"depth_issues"`
	GrossPnl           decimal.Decimal     `json:"gross_pnl"`
	NetPnl             decimal.NullDecimal `json:"net_pnl"`
	NetPnlPct          decimal.NullDecimal `json:"net_pnl_pct"`
	BreakevenSpreadPct decimal.NullDecimal `json:"breakeven_spread_pct"`
}

// Severity is how urgent a notification is.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// NotificationTopic names what kind of thing a notification tells of.
type NotificationTopic string

// Notification is one notification of the inbox, from GET /v1/notifications.
type Notification struct {
	ID         string            `json:"id"`
	Number     int64             `json:"number"`
	Topic      NotificationTopic `json:"topic"`
	Severity   Severity          `json:"severity"`
	Title      string            `json:"title"`
	Body       string            `json:"body"`
	Detail     string            `json:"detail,omitempty"`
	DealID     string            `json:"deal_id,omitempty"`
	PositionID string            `json:"position_id,omitempty"`
	Venue      string            `json:"venue,omitempty"`
	Symbol     string            `json:"symbol,omitempty"`
	Data       json.RawMessage   `json:"data,omitempty"`
	OccurredAt time.Time         `json:"occurred_at"`
	ReadAt     *time.Time        `json:"read_at"`
	Deliveries []Delivery        `json:"deliveries,omitempty"`
}

// NotificationList is a page of the inbox. NotifierSeenAt is nil until notifier
// has run.
type NotificationList struct {
	Notifications  []Notification `json:"notifications"`
	Unread         int            `json:"unread"`
	NotifierSeenAt *time.Time     `json:"notifier_seen_at"`
}

// DeliveryState is where one delivery of a notification is.
type DeliveryState string

const (
	DeliveryDelivered DeliveryState = "delivered"
	DeliveryFailed    DeliveryState = "failed"
)

// Delivery is one notification to one channel, from GET /v1/notifications/{id}.
type Delivery struct {
	Destination   string        `json:"destination"`
	Kind          string        `json:"kind"`
	State         DeliveryState `json:"state"`
	Attempts      int           `json:"attempts"`
	NextAttemptAt *time.Time    `json:"next_attempt_at,omitempty"`
	LastError     string        `json:"last_error,omitempty"`
	DeliveredAt   *time.Time    `json:"delivered_at"`
}

// Destination is one channel notifications are pushed to, from GET
// /v1/notification-destinations. The API never serves its address: Target is its
// host and last characters.
type Destination struct {
	ID              string     `json:"id"`
	Kind            string     `json:"kind"`
	Name            string     `json:"name"`
	Target          string     `json:"target"`
	Enabled         bool       `json:"enabled"`
	DisabledReason  string     `json:"disabled_reason,omitempty"`
	MinSeverity     Severity   `json:"min_severity"`
	Topics          []string   `json:"topics"`
	Minimal         bool       `json:"minimal"`
	HeldUntil       *time.Time `json:"held_until,omitempty"`
	Pending         int        `json:"pending"`
	Failed          int        `json:"failed"`
	LastDeliveredAt *time.Time `json:"last_delivered_at"`
	LastError       string     `json:"last_error,omitempty"`
}

// DestinationReply is what adding and changing a channel answer. Secret is set
// when a signing secret was just made, and is never served again.
type DestinationReply struct {
	Destination
	Secret string `json:"secret,omitempty"`
}

// TestReply is what testing a channel answers: the notification that is the
// test.
type TestReply struct {
	NotificationID string `json:"notification_id"`
}

// LiquidationLevels are the distances to liquidation, in percent, at which the
// operator is told about a leg. PUT /v1/liquidation-warnings takes them.
type LiquidationLevels struct {
	WarnPct   decimal.Decimal `json:"warn_pct"`
	UrgentPct decimal.Decimal `json:"urgent_pct"`
}

// LiquidationLevelSettings are the levels as GET /v1/liquidation-warnings serves
// them. Default is that none were set.
type LiquidationLevelSettings struct {
	LiquidationLevels
	Default bool `json:"default"`
}

// RuleWarningDistances are how near its limit a figure of an entry or exit rule
// must be for the operator to be told that the rule is close. A null one warns of
// nothing. GET and PUT /v1/rule-warnings serve and take them.
type RuleWarningDistances struct {
	FundingAPRPct decimal.NullDecimal `json:"funding_apr_pct"`
	SpreadPct     decimal.NullDecimal `json:"spread_pct"`
}

// NotificationsRead is what POST /v1/notifications/read answers.
type NotificationsRead struct {
	Marked int `json:"marked"`
}

// The sending of a move that Gembo sends, and where its calls are (issue #384).
const (
	SendApproved  = "approved"
	SendSending   = "sending"
	SendStopped   = "stopped"
	SendDone      = "done"
	SendCancelled = "cancelled"
)

// The states of one call.
const (
	SendSubmitting = "submitting"
	SendSubmitted  = "submitted"
	SendUnknown    = "unknown"
)

// Send is the sending of a transfer by Gembo.
type Send struct {
	State         string     `json:"state"`
	Reason        string     `json:"reason"`
	ApprovedUntil *time.Time `json:"approved_until"`
}

// MoveCall is one call to a venue of a move Gembo sends, and whose transfer key
// makes it.
type MoveCall struct {
	N          int             `json:"n"`
	FromName   string          `json:"from_name"`
	FromWallet string          `json:"from_wallet"`
	ToName     string          `json:"to_name"`
	ToWallet   string          `json:"to_wallet"`
	Amount     decimal.Decimal `json:"amount"`
	KeyName    string          `json:"key_name"`
	KeyTitle   string          `json:"key_title"`
	State      string          `json:"state"`
	Reason     string          `json:"reason"`
	Proof      string          `json:"proof"`
}

// MovePlan is a plan of a move Gembo would send, from GET /v1/moves/plan.
type MovePlan struct {
	Plan
	Calls  []MoveCall `json:"calls"`
	Digest string     `json:"digest"`
	Caps   *MoveCaps  `json:"caps"`
}

// MoveCaps are the caps of a coin and what already counts against them.
type MoveCaps struct {
	Effective TransferCaps `json:"effective"`
	Used      MoveUsage    `json:"used"`
}

// TransferCaps are the four figures a move is held to.
type TransferCaps struct {
	PerTransfer          decimal.Decimal `json:"per_transfer"`
	PerDay               decimal.Decimal `json:"per_day"`
	PerDestinationPerDay decimal.Decimal `json:"per_destination_per_day"`
	InTransit            decimal.Decimal `json:"in_transit"`
}

// MoveUsage is what already counts against the caps.
type MoveUsage struct {
	Day            decimal.Decimal `json:"day"`
	DestinationDay decimal.Decimal `json:"destination_day"`
	InTransit      decimal.Decimal `json:"in_transit"`
}

// MoveSending is what the server does with a confirmed move now.
type MoveSending struct {
	On      bool   `json:"on"`
	Mode    string `json:"mode"`
	Problem string `json:"problem"`
}

// UserLimits are a user's limits of a coin.
type UserLimits struct {
	Coin                 string          `json:"coin"`
	PerTransfer          decimal.Decimal `json:"per_transfer"`
	PerDay               decimal.Decimal `json:"per_day"`
	PerDestinationPerDay decimal.Decimal `json:"per_destination_per_day"`
	InTransit            decimal.Decimal `json:"in_transit"`
}

// CoinLimit are the limits of a coin: the user's, the server's, and what holds.
type CoinLimit struct {
	Coin      string          `json:"coin"`
	Limits    *UserLimits     `json:"limits"`
	Ceiling   *TransferCaps   `json:"ceiling"`
	Effective *TransferCaps   `json:"effective"`
	Problem   string          `json:"problem"`
	UsedToday decimal.Decimal `json:"used_today"`
	InTransit decimal.Decimal `json:"in_transit"`
}

// MoveLimits is what a user's moves are held to, from GET /v1/move-limits.
type MoveLimits struct {
	CanMoveFunds bool        `json:"can_move_funds"`
	PausedAt     *time.Time  `json:"paused_at"`
	Sending      MoveSending `json:"sending"`
	Coins        []CoinLimit `json:"coins"`
}

// TransferKey is a key that may move money, without its secrets.
type TransferKey struct {
	ID        string   `json:"id"`
	AccountID string   `json:"account_id"`
	Title     string   `json:"title"`
	APIKey    string   `json:"api_key"` // masked
	Check     KeyCheck `json:"check"`
}

// HaltKind is why the platform is halted.
type HaltKind string

// The kinds of a halt.
const (
	HaltMaintenance HaltKind = "maintenance"
	HaltIncident    HaltKind = "incident"
)

// HaltSource is what halted.
type HaltSource string

// HaltByGuard is a halt the order guard made by itself.
const HaltByGuard HaltSource = "guard"

// HaltNotice is what a user is told of the halt that holds, as GET
// /v1/order-guard serves it: never the staff's note or who halted.
type HaltNotice struct {
	Kind         HaltKind   `json:"kind"`
	Message      string     `json:"message"`
	Since        time.Time  `json:"since"`
	ExpectedBack *time.Time `json:"expected_back"`
}

// PlatformHalt is one halt of the whole platform, as the admin API serves it.
type PlatformHalt struct {
	ID           string     `json:"id"`
	Kind         HaltKind   `json:"kind"`
	Source       HaltSource `json:"source"`
	Message      string     `json:"message"`
	Note         string     `json:"note"`
	ExpectedBack *time.Time `json:"expected_back"`
	StartedAt    time.Time  `json:"started_at"`
	StartedBy    string     `json:"started_by"`
	UpdatedAt    time.Time  `json:"updated_at"`
	UpdatedBy    string     `json:"updated_by"`
	EndedAt      *time.Time `json:"ended_at"`
	EndedBy      string     `json:"ended_by"`
}

// HaltWaiting is what of all users can open once trading resumes.
type HaltWaiting struct {
	Trades  int `json:"trades"`
	Entries int `json:"entries"`
}

// HaltStatus is the halt that holds and what hangs on it, as GET
// /v1/order-guard/halt of the admin API serves it.
type HaltStatus struct {
	Halted            bool                `json:"halted"`
	Halt              *PlatformHalt       `json:"halt"`
	Waiting           HaltWaiting         `json:"waiting"`
	SuggestedMessages map[HaltKind]string `json:"suggested_messages"`
}

// HaltReply is the answer of a halt.
type HaltReply struct {
	HaltStatus
	Started bool `json:"started"`
}

// ResumeReply is the answer of a resume.
type ResumeReply struct {
	HaltStatus
	Resumed bool          `json:"resumed"`
	Ended   *PlatformHalt `json:"ended"`
}
