package notify

// What position-manager's rule watcher says of an entry or exit by rules that
// has not happened (issue #371): a rule is close, something holds the order, a
// stop-loss or max hold has not closed, and rules that cannot be judged. What
// happened is told from the deal events (events.go).

import (
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// WorkOrder is the order a message is about.
type WorkOrder struct {
	UserID, DealID, PositionID    string
	Symbol, LongVenue, ShortVenue string
	Phase                         domain.WorkPhase
}

// RuleFigure is one condition of a rule as it reads.
type RuleFigure struct {
	Figure domain.Figure       `json:"figure"`
	Op     domain.RuleOp       `json:"op"`
	Limit  decimal.Decimal     `json:"limit"`
	Value  decimal.NullDecimal `json:"value"`
	Met    bool                `json:"met"`
}

// UnknownFigure is a figure that the rules compare and that cannot be read, and
// why, as a code.
type UnknownFigure struct {
	Figure domain.Figure `json:"figure"`
	Why    string        `json:"why"`
}

// ruleCloseData, stuckData, overdueData and blindData are the data of the
// messages.
type ruleCloseData struct {
	Phase      domain.WorkPhase `json:"phase"`
	Rule       int              `json:"rule"`
	RuleText   string           `json:"rule_text"`
	Conditions []RuleFigure     `json:"conditions"`
}

type stuckData struct {
	Phase  domain.WorkPhase `json:"phase"`
	Reason string           `json:"reason,omitempty"`
	Since  *time.Time       `json:"since,omitempty"`
}

type overdueData struct {
	Phase   domain.WorkPhase    `json:"phase"`
	Trigger string              `json:"trigger"`
	Reason  string              `json:"reason,omitempty"`
	Spread  decimal.NullDecimal `json:"spread_pct"`
	Limit   decimal.NullDecimal `json:"limit_pct"`
}

type blindData struct {
	Phase    domain.WorkPhase `json:"phase"`
	Unknown  []UnknownFigure  `json:"unknown"`
	StopLoss bool             `json:"stop_loss"`
}

// RuleClose is that a rule is within the user's distance of holding. rule is its
// number, from 1.
func RuleClose(o WorkOrder, rule int, text string, figures []RuleFigure, key string, at time.Time) domain.Notification {
	n := o.notification(domain.TopicDealRuleClose, key, at)
	n.Title = fmt.Sprintf("%s rule close: %s", capitalized(string(o.Phase)), o.Symbol)
	parts := make([]string, len(figures))
	for i, f := range figures {
		now := "not read"
		if f.Value.Valid {
			now = "now " + f.Value.Decimal.Round(4).String()
		}
		if f.Met {
			now += ", holds"
		}
		parts[i] = fmt.Sprintf("%s %s %s (%s)", f.Figure, f.Op, f.Limit, now)
	}
	n.Body = fmt.Sprintf("Rule %d of the %s of %s is close to holding: %s. Nothing is sent until it holds.",
		rule, o.Phase, o.pair(), strings.Join(parts, " and "))
	n.Data = data(ruleCloseData{Phase: o.Phase, Rule: rule, RuleText: text, Conditions: figures})
	return n
}

// Stuck is that a rule holds and something other than the market keeps the order
// from sending. reason is the order's hold reason and detail what was said of
// it, which stays in the inbox.
func Stuck(o WorkOrder, reason, detail string, since time.Time, key string, at time.Time) domain.Notification {
	n := o.notification(domain.TopicDealStuck, key, at)
	n.Title = fmt.Sprintf("%s held: %s", capitalized(string(o.Phase)), o.Symbol)
	n.Body = fmt.Sprintf("A rule of the %s of %s holds, but nothing is being sent because %s.", o.Phase, o.pair(),
		heldBecause(reason))
	n.Detail = detail
	since = since.UTC()
	n.Data = data(stuckData{Phase: o.Phase, Reason: reason, Since: &since})
	return n
}

// Overdue is that a stop-loss or a max hold was reached and the position is
// still open. trigger is domain.ChunkByStopLoss or ChunkByMaxHold; reason is
// what holds the order, empty when that is not known.
func Overdue(o WorkOrder, trigger, reason, detail string, spread, limit decimal.NullDecimal, key string,
	at time.Time) domain.Notification {
	n := o.notification(domain.TopicDealStuck, key, at)
	what, reached := "Stop-loss", "reached the stop-loss of its exit"
	if trigger == domain.ChunkByMaxHold {
		what, reached = "Max hold", "has been held for the longest time its exit allows"
	} else {
		n.Severity = domain.SeverityCritical
		if spread.Valid && limit.Valid {
			reached += fmt.Sprintf(" (exit spread %s%%, stop-loss %s%%)", spread.Decimal.Round(4), limit.Decimal)
		}
	}
	n.Title = fmt.Sprintf("%s not closed: %s", what, o.Symbol)
	n.Body = fmt.Sprintf("%s %s and is still open", o.pair(), reached)
	if reason != "" {
		n.Body += " because " + heldBecause(reason)
	}
	n.Body += ". Check the position: gembo positions show " + o.PositionID
	n.Detail = detail
	n.Data = data(overdueData{Phase: o.Phase, Trigger: trigger, Reason: reason, Spread: spread, Limit: limit})
	return n
}

// Blind is that figures the rules compare cannot be read, so that the order
// waits, and, with stopLoss, that its stop-loss is not being checked either.
func Blind(o WorkOrder, unknown []UnknownFigure, stopLoss bool, key string, at time.Time) domain.Notification {
	n := o.notification(domain.TopicDealStuck, key, at)
	n.Title = fmt.Sprintf("%s rules cannot be judged: %s", capitalized(string(o.Phase)), o.Symbol)
	parts := make([]string, len(unknown))
	for i, u := range unknown {
		parts[i] = fmt.Sprintf("%s is unknown (%s)", u.Figure, u.Why)
	}
	n.Body = fmt.Sprintf("The %s rules of %s cannot be judged: %s. Nothing is sent for a figure that is not known.",
		o.Phase, o.pair(), strings.Join(parts, ", "))
	if stopLoss {
		n.Severity = domain.SeverityCritical
		n.Body += " The stop-loss is not being checked either. Check the position."
	}
	n.Data = data(blindData{Phase: o.Phase, Unknown: unknown, StopLoss: stopLoss})
	return n
}

// notification is the part that every message of an order has.
func (o WorkOrder) notification(topic domain.NotificationTopic, key string, at time.Time) domain.Notification {
	return domain.Notification{
		UserID: o.UserID, Topic: topic, DedupeKey: key, OccurredAt: at,
		DealID: o.DealID, PositionID: o.PositionID, GroupKey: o.DealID, Symbol: o.Symbol,
	}
}

func (o WorkOrder) pair() string {
	return fmt.Sprintf("%s (long %s, short %s)", o.Symbol, o.LongVenue, o.ShortVenue)
}

// heldBecause says what a hold reason means. It is made of the reason's code
// alone: what was said of the hold can name an account or a venue's error.
func heldBecause(reason string) string {
	switch reason {
	case "order_guard/path_off":
		return "the order guard's switch for it is off"
	case "order_guard/kill_switch":
		return "the kill switch is on"
	case "order_guard/trading_paused":
		return "you paused your trading"
	case "order_guard/mode_off":
		return "the order guard is off"
	case "order_guard/dry_run":
		return "the order guard is in dry-run mode, which sends nothing"
	case "order_guard/cap_not_set":
		return "a cap of the order guard is not set"
	case "order_limits":
		return "a venue's order limits do not allow the chunk"
	case "close_failed":
		return "a close of the position failed, so it is not sent again by itself"
	case "feed_stale":
		return "the position feed is not current"
	}
	switch kind, rule, _ := strings.Cut(reason, "/"); {
	case kind == "order_guard" && strings.HasPrefix(rule, "max_"):
		return "the order would pass the order guard's cap " + rule
	case kind == "order_guard":
		return "the order guard refuses it"
	case kind == "credential":
		return "a leg's exchange credential cannot be used"
	}
	return "of " + reason
}
