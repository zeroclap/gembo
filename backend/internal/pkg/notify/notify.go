// Package notify says what Gembo tells its users (issue #356, design in #350):
// the topics, the text of each message, and what may be in it. A feature says
// what happened, with Raise or inside its own transaction after Prepare, and
// knows nothing of who reads it or how.
//
// A title, a body and the data of a notification may be shown or sent anywhere,
// so they are made of venues, symbols, ids and the figures the message is about:
// never a key, an account's name or id, an email, a balance or an error text of
// a venue. Such a text goes in Detail, redacted, which stays in the inbox.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/redact"
)

// What is kept of each text, in bytes.
const (
	maxTitle  = 200
	maxBody   = 1000
	maxDetail = 1000
	maxName   = 200
	maxKey    = 500
	maxData   = 6000 // the database's cap is 8 KB of jsonb
)

// topics is every topic and how urgent it is unless the message says otherwise.
var topics = map[domain.NotificationTopic]domain.Severity{
	domain.TopicPositionLiquidated:  domain.SeverityCritical,
	domain.TopicPositionLegLost:     domain.SeverityCritical,
	domain.TopicPositionCloseFailed: domain.SeverityCritical,
	domain.TopicOrderUnknown:        domain.SeverityCritical,
	domain.TopicPositionOpenFailed:  domain.SeverityWarning,
	domain.TopicMarginFailed:        domain.SeverityWarning,
	domain.TopicMarginBlocked:       domain.SeverityWarning,
	domain.TopicMarginCloseBlocked:  domain.SeverityCritical,
	domain.TopicMarginAdded:         domain.SeverityInfo,
	domain.TopicGuardHalted:         domain.SeverityWarning,
	domain.TopicGuardResumed:        domain.SeverityWarning,
	domain.TopicPositionOpened:      domain.SeverityInfo,
	domain.TopicPositionClosed:      domain.SeverityInfo,
	domain.TopicDealTriggered:       domain.SeverityInfo,
	domain.TopicDealExpired:         domain.SeverityInfo,
	domain.TopicChannelDisabled:     domain.SeverityWarning,
	domain.TopicChannelTest:         domain.SeverityInfo,
	// A leg under its urgent level is raised as critical.
	domain.TopicPositionLiquidationNear:  domain.SeverityWarning,
	domain.TopicPositionLiquidationClear: domain.SeverityInfo,
	domain.TopicPositionRiskUnknown:      domain.SeverityWarning,
	domain.TopicPositionRiskKnown:        domain.SeverityInfo,
	// An end that left something for the user to look at is raised as a warning.
	domain.TopicDealEntryEnded: domain.SeverityInfo,
	domain.TopicDealExitEnded:  domain.SeverityInfo,
	domain.TopicDealRuleClose:  domain.SeverityInfo,
	// A held stop-loss is raised as critical.
	domain.TopicDealStuck: domain.SeverityWarning,
	// Money whose whereabouts are not known is what a user looks at first.
	domain.TopicTransferDone:    domain.SeverityInfo,
	domain.TopicTransferFailed:  domain.SeverityWarning,
	domain.TopicTransferUnknown: domain.SeverityCritical,
}

// Topics is every topic there is, in order of name.
func Topics() []domain.NotificationTopic {
	out := make([]domain.NotificationTopic, 0, len(topics))
	for t := range topics {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// CheckTopicPattern refuses a pattern of a destination's topics that could never
// match: it is a topic, a prefix of topics ending in ".*", or "*".
func CheckTopicPattern(pattern string) error {
	for t := range topics {
		if domain.TopicMatches(pattern, t) {
			return nil
		}
	}
	return fmt.Errorf("no topic matches %q", pattern)
}

// Prepare makes n what may be stored: it gives it its topic's severity when it
// has none, redacts and cuts every text and refuses a notification of no topic,
// with no title or with no dedupe key.
func Prepare(n *domain.Notification) error {
	severity, known := topics[n.Topic]
	switch {
	case !known:
		return fmt.Errorf("notify: %q is not a topic", n.Topic)
	case n.Severity == "":
		n.Severity = severity
	case !n.Severity.Valid():
		return fmt.Errorf("notify %s: %q is not a severity", n.Topic, n.Severity)
	}
	n.Title = redact.Text(n.Title, maxTitle)
	n.Body = redact.Text(n.Body, maxBody)
	n.Detail = redact.Text(n.Detail, maxDetail)
	n.Venue = redact.Text(n.Venue, maxName)
	n.Symbol = redact.Text(n.Symbol, maxName)
	n.GroupKey = redact.Text(n.GroupKey, maxName)
	switch {
	case n.Title == "":
		return fmt.Errorf("notify %s: no title", n.Topic)
	case n.DedupeKey == "":
		return fmt.Errorf("notify %s: no dedupe key", n.Topic)
	case len(n.DedupeKey) > maxKey:
		// Cutting a key could make one of two.
		return fmt.Errorf("notify %s: the dedupe key is over %d bytes", n.Topic, maxKey)
	}
	n.Data = cleanData(n.Data)
	if n.OccurredAt.IsZero() {
		n.OccurredAt = time.Now()
	}
	n.OccurredAt = n.OccurredAt.UTC().Truncate(time.Microsecond) // as the database keeps it
	return nil
}

// Writer stores notifications (store.NotificationStore).
type Writer interface {
	RaiseNotifications(ctx context.Context, ns ...domain.Notification) error
}

// Raise prepares ns, each for the user it names, and stores them. Raising what
// has the dedupe key of a notification the user has stores nothing, so whatever
// repeats a check raises again without harm.
func Raise(ctx context.Context, w Writer, ns ...domain.Notification) error {
	prepared := slices.Clone(ns)
	for i := range prepared {
		if prepared[i].UserID == "" {
			return errors.New("notify: a notification with no user")
		}
		if err := Prepare(&prepared[i]); err != nil {
			return err
		}
	}
	return w.RaiseNotifications(ctx, prepared...)
}

// cleanData is raw as the data of a notification: a JSON object, its strings
// redacted and cut short, and not over the cap.
func cleanData(raw json.RawMessage) json.RawMessage {
	empty := json.RawMessage(`{}`)
	if len(raw) == 0 {
		return empty
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree map[string]any
	if err := dec.Decode(&tree); err != nil || tree == nil {
		return empty
	}
	b, err := json.Marshal(scrub(tree))
	if err != nil {
		return empty
	}
	if len(b) > maxData {
		return json.RawMessage(`{"truncated":true}`)
	}
	return b
}

func scrub(v any) any {
	switch t := v.(type) {
	case string:
		return redact.Text(t, maxName)
	case []any:
		for i := range t {
			t[i] = scrub(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = scrub(t[k])
		}
	}
	return v
}

// data is v as the data of a notification.
func data(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
