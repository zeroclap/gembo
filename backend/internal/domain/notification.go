package domain

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/shopspring/decimal"
)

// Notifications (issue #356, design in #350): what Gembo tells one user. A
// notification is stored once, in Postgres, and those rows are the user's inbox:
// whatever shows or pushes one reads it from there. A feature says what happened
// and knows nothing of who reads it or how (internal/pkg/notify).

// Severity is how urgent a notification is.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// severities is every severity, the worst first.
var severities = []Severity{SeverityCritical, SeverityWarning, SeverityInfo}

// Valid reports whether s is a severity.
func (s Severity) Valid() bool { return slices.Contains(severities, s) }

// AndWorse is s and every severity worse than it, or nil when s is none.
func (s Severity) AndWorse() []Severity {
	i := slices.Index(severities, s)
	if i < 0 {
		return nil
	}
	return slices.Clone(severities[:i+1])
}

// NotificationTopic names what kind of thing happened.
type NotificationTopic string

// The topics. internal/pkg/notify says what raises each and how urgent it is.
const (
	TopicPositionLiquidated  NotificationTopic = "position.liquidated"
	TopicPositionLegLost     NotificationTopic = "position.leg_lost"
	TopicPositionCloseFailed NotificationTopic = "position.close_failed"
	TopicOrderUnknown        NotificationTopic = "order.unknown"
	TopicPositionOpenFailed  NotificationTopic = "position.open_failed"
	TopicMarginFailed        NotificationTopic = "margin.failed"
	TopicMarginAdded         NotificationTopic = "margin.added"
	TopicMarginBlocked       NotificationTopic = "margin.blocked"
	TopicMarginCloseBlocked  NotificationTopic = "margin.close_blocked"
	TopicGuardHalted         NotificationTopic = "guard.halted"
	TopicGuardResumed        NotificationTopic = "guard.resumed"
	TopicPositionOpened      NotificationTopic = "position.opened"
	TopicPositionClosed      NotificationTopic = "position.closed"
	TopicDealTriggered       NotificationTopic = "deal.triggered"
	TopicDealExpired         NotificationTopic = "deal.expired"
	TopicChannelDisabled     NotificationTopic = "channel.disabled"
	TopicChannelTest         NotificationTopic = "channel.test"
	// What the risk watcher says of a leg (issue #360).
	TopicPositionLiquidationNear  NotificationTopic = "position.liquidation_near"
	TopicPositionLiquidationClear NotificationTopic = "position.liquidation_clear"
	TopicPositionRiskUnknown      NotificationTopic = "position.risk_unknown"
	TopicPositionRiskKnown        NotificationTopic = "position.risk_known"
	// What is said of an entry or exit by rules (issue #371).
	TopicDealEntryEnded NotificationTopic = "deal.entry_ended"
	TopicDealExitEnded  NotificationTopic = "deal.exit_ended"
	TopicDealRuleClose  NotificationTopic = "deal.rule_close"
	TopicDealStuck      NotificationTopic = "deal.stuck"
	// What is said of a move that Gembo sends (issue #384).
	TopicTransferDone    NotificationTopic = "transfer.done"
	TopicTransferFailed  NotificationTopic = "transfer.failed"
	TopicTransferUnknown NotificationTopic = "transfer.unknown"
)

// Notification is one thing one user should know. Title and Body are written
// once, as plain text, so that everything that shows the notification says the
// same, and hold nothing that may not leave Gembo: no key, account name or id,
// email, balance or venue's own error text. That text is Detail, which stays in
// the inbox.
type Notification struct {
	ID     string `json:"id"`
	UserID string `json:"-"`
	// Number orders the inbox: notifier gives them as it stores, and a
	// notification without one is not listed yet. 0 is none.
	Number   int64             `json:"number"`
	Topic    NotificationTopic `json:"topic"`
	Severity Severity          `json:"severity"`
	Title    string            `json:"title"`
	Body     string            `json:"body"`
	Detail   string            `json:"detail,omitempty"`
	// The references: ids and names, never a URL.
	DealID     string `json:"deal_id,omitempty"`
	PositionID string `json:"position_id,omitempty"`
	Venue      string `json:"venue,omitempty"`
	Symbol     string `json:"symbol,omitempty"`
	// Data is the figures of the message, by topic.
	Data json.RawMessage `json:"data,omitempty"`
	// DedupeKey names the thing that happened: raising it again for the same
	// user stores nothing.
	DedupeKey string `json:"-"`
	// GroupKey is the same for notifications that belong together, those of one
	// deal.
	GroupKey   string     `json:"group_key,omitempty"`
	OccurredAt time.Time  `json:"occurred_at"`
	CreatedAt  time.Time  `json:"created_at"`
	ReadAt     *time.Time `json:"read_at"`
	// Deliveries is where the notification was pushed, served with one
	// notification and not with a list.
	Deliveries []Delivery `json:"deliveries,omitempty"`
}

// NotifiableEvent is a deal event that notifier has not read yet, with what a
// message says of its deal.
type NotifiableEvent struct {
	DealEvent
	Symbol          string
	LongExchangeID  string
	ShortExchangeID string
	// HasRules is that the deal has a work order.
	HasRules bool
}

// EventNotification is a notification and the deal events it was made of, which
// count as read once it is stored.
type EventNotification struct {
	EventIDs     []int64
	Notification Notification
}

// NotifierStatus is the last heartbeat of notifier: when, and how many deal
// events it had not read and deliveries it had not sent by then. The zero value
// is that it never ran.
type NotifierStatus struct {
	SeenAt          time.Time `json:"seen_at"`
	Backlog         int       `json:"backlog"`
	DeliveryBacklog int       `json:"delivery_backlog"`
}

// LegLostEvent is a leg that the venue holds less of than Gembo did, without
// Gembo having asked (issue #356). It records what the position reactor saw; it
// decides nothing, and why the contracts are gone is liquidation_detected's to
// say, when the venue says it.
type LegLostEvent struct {
	Leg   string `json:"leg"`
	Venue string `json:"venue"`
	// Contracts are those gone, and RemainingContracts and RemainingBaseQty what
	// the venue still holds. Whole is that it holds none.
	Contracts          decimal.Decimal `json:"contracts"`
	RemainingContracts decimal.Decimal `json:"remaining_contracts"`
	RemainingBaseQty   decimal.Decimal `json:"remaining_base_qty"`
	Whole              bool            `json:"whole"`
}
