package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Delivery of notifications (issue #358, design in #350). A destination is
// where a user wants them pushed, and a delivery one notification to one
// destination. notifier sends; the channels are its senders, and nothing that
// raises a notification knows of them.

// ChannelKind is the kind of a destination.
type ChannelKind string

// ChannelWebhook posts signed JSON to an address of the user's. It is the only
// kind so far.
const ChannelWebhook ChannelKind = "webhook"

// MaxPushAge is how old a notification may be, counted from what it tells of,
// and still be pushed. An older one, found after a long outage, is listed only.
const MaxPushAge = 24 * time.Hour

// Destination is one place a user's notifications are pushed. It never serves
// its address or signing secret: Target is the host and the last characters.
type Destination struct {
	ID     string      `json:"id"`
	UserID string      `json:"-"`
	Kind   ChannelKind `json:"kind"`
	Name   string      `json:"name"`
	Target string      `json:"target"`
	// Enabled is that new notifications are pushed here. DisabledReason says why
	// Gembo switched it off, and is empty when the user did.
	Enabled        bool   `json:"enabled"`
	DisabledReason string `json:"disabled_reason,omitempty"`
	// MinSeverity is the least urgent severity pushed, and Topics the topics:
	// none is every topic, and a pattern may end in ".*".
	MinSeverity Severity `json:"min_severity"`
	Topics      []string `json:"topics"`
	// Minimal is that the message says only how urgent it is.
	Minimal bool `json:"minimal"`
	// HeldUntil is set while the receiver has asked not to be sent to.
	HeldUntil *time.Time `json:"held_until,omitempty"`
	// Pending and Failed count its deliveries waiting now and given up in the
	// last day. LastError is what the oldest waiting one failed with.
	Pending         int        `json:"pending"`
	Failed          int        `json:"failed"`
	LastDeliveredAt *time.Time `json:"last_delivered_at"`
	LastError       string     `json:"last_error,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	// Settings is the address and the signing secret, encrypted. It is never
	// served.
	Settings string `json:"-"`
}

// Wants reports whether a notification of the destination's user is pushed to
// it. The notice that a channel was switched off goes to every other channel
// that takes its severity, whatever its topics. A test is not asked about: it
// goes to the one destination it tests.
func (d Destination) Wants(n Notification) bool {
	if !d.Enabled || !slices.Contains(d.MinSeverity.AndWorse(), n.Severity) {
		return false
	}
	if len(d.Topics) == 0 || n.Topic == TopicChannelDisabled {
		return true
	}
	return slices.ContainsFunc(d.Topics, func(p string) bool { return TopicMatches(p, n.Topic) })
}

// TopicMatches reports whether pattern covers topic: "*", the topic itself, or
// a prefix ending in ".*".
func TopicMatches(pattern string, topic NotificationTopic) bool {
	if pattern == "*" || pattern == string(topic) {
		return true
	}
	prefix, ok := strings.CutSuffix(pattern, "*")
	return ok && strings.HasSuffix(prefix, ".") && strings.HasPrefix(string(topic), prefix)
}

// DeliveryState is where one delivery is.
type DeliveryState string

const (
	DeliveryPending   DeliveryState = "pending" // waiting, or to be tried again
	DeliverySending   DeliveryState = "sending"
	DeliveryDelivered DeliveryState = "delivered"
	DeliveryFailed    DeliveryState = "failed" // given up; the inbox keeps the notification
)

// Delivery is one notification to one destination, as the user is shown it.
type Delivery struct {
	ID            string        `json:"id"`
	DestinationID string        `json:"destination_id"`
	Destination   string        `json:"destination"` // its name
	Kind          ChannelKind   `json:"kind"`
	State         DeliveryState `json:"state"`
	Attempts      int           `json:"attempts"`
	// NextAttemptAt is when a waiting one is tried next.
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	DeliveredAt   *time.Time `json:"delivered_at"`
}

// ClaimedDelivery is a delivery that one sender has taken to send now. Until
// its claim runs out nothing else sends to its destination.
type ClaimedDelivery struct {
	ID    string
	Claim string
	// Attempts counts this one. Age is how long ago the delivery was queued, by
	// the database's clock.
	Attempts     int
	Age          time.Duration
	Notification Notification
	Destination  Destination
}

// DeliveryResult is what became of a claimed delivery.
type DeliveryResult struct {
	// State is delivered, pending (tried again in RetryIn) or failed.
	State   DeliveryState
	Error   string
	RetryIn time.Duration
	// HoldFor keeps every delivery of the destination waiting that long, as its
	// receiver asked.
	HoldFor time.Duration
	// Gone switches the destination off: its receiver said it is gone. Announce,
	// when set, is the notification that tells the user.
	Gone     bool
	Announce *Notification
}

// SendResult is how one attempt to send went.
type SendResult int

const (
	SendDelivered SendResult = iota + 1 // the receiver took it
	SendRetry                           // it may work later
	SendGone                            // the receiver no longer exists
	SendRefused                         // Gembo will not send it, and trying again would not help
)

// SendOutcome is what a sender says of one attempt. Error never holds the
// address, which may carry a secret.
type SendOutcome struct {
	Result     SendResult
	RetryAfter time.Duration // the receiver's own wish, or 0
	Error      string
}

// WebhookSettings is what a webhook destination holds, encrypted.
type WebhookSettings struct {
	URL    string `json:"url"`
	Secret string `json:"secret"` // "whsec_" and the key in base64
}

// Encode is the settings as they are encrypted.
func (s WebhookSettings) Encode() (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}
