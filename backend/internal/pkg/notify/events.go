package notify

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/zeroclap/gembo/internal/domain"
)

// FromEvents is the notifications that deal events make. An event of a kind that
// no topic covers, or one derived by a migration, makes none. Events that say one
// thing to one user make one notification, the one that says most of it, which
// lists all of them.
func FromEvents(events []domain.NotifiableEvent) []domain.EventNotification {
	type key struct{ user, dedupe string }
	var (
		out     []domain.EventNotification
		index   = map[key]int{}
		weights []int
	)
	for _, e := range events {
		n, weight, ok := fromEvent(e)
		if !ok {
			continue
		}
		if err := Prepare(&n); err != nil {
			slog.Error("notification not made", "event", e.ID, "kind", e.Kind, "error", err)
			continue
		}
		k := key{n.UserID, n.DedupeKey}
		i, found := index[k]
		if !found {
			index[k] = len(out)
			out = append(out, domain.EventNotification{EventIDs: []int64{e.ID}, Notification: n})
			weights = append(weights, weight)
			continue
		}
		out[i].EventIDs = append(out[i].EventIDs, e.ID)
		if weight > weights[i] {
			out[i].Notification, weights[i] = n, weight
		}
	}
	return out
}

// The weights of the events that say an open failed: what was not sent says why.
const (
	weightRolledBack = 1
	weightFailed     = 2
	weightNotSent    = 3
)

// fromEvent is the notification of one event, its weight among those of the same
// thing, and whether it makes one.
func fromEvent(e domain.NotifiableEvent) (domain.Notification, int, bool) {
	n := domain.Notification{
		UserID: e.UserID, DealID: e.DealID, PositionID: e.PositionID, Symbol: e.Symbol,
		GroupKey: e.DealID, OccurredAt: e.At,
	}
	if e.Derived {
		return n, 0, false
	}
	// dedupe is the key of what happens once to a deal, and once of what can
	// happen to it again.
	dedupe := func(what string, parts ...string) {
		n.DedupeKey = strings.Join(append([]string{what, e.DealID}, parts...), ":")
	}
	once := func(what string) { dedupe(what, fmt.Sprint(e.ID)) }
	pair := fmt.Sprintf("%s (long %s, short %s)", e.Symbol, e.LongExchangeID, e.ShortExchangeID)
	venueOf := func(leg string) string {
		switch leg {
		case "long":
			return e.LongExchangeID
		case "short":
			return e.ShortExchangeID
		}
		return ""
	}

	switch e.Kind {
	case domain.EventLiquidation:
		p := payload[domain.LiquidationEvent](e)
		what, did := "Liquidation", "liquidated"
		if p.Kind == domain.ForcedADL {
			what, did = "Auto-deleveraging", "auto-deleveraged"
		}
		n.Topic, n.Venue, n.Data = domain.TopicPositionLiquidated, p.Venue, data(p)
		if !p.At.IsZero() {
			n.OccurredAt = p.At
		}
		n.Title = fmt.Sprintf("%s: %s %s leg on %s", what, e.Symbol, p.Leg, p.Venue)
		n.Body = fmt.Sprintf("%s %s %s of the %s leg of %s at an average price of %s. Check the position.",
			p.Venue, did, p.BaseQty, p.Leg, pair, p.Price)
		dedupe("liquidated", p.VenueOrderID)

	case domain.EventLegLost:
		p := payload[domain.LegLostEvent](e)
		n.Topic, n.Venue, n.Data = domain.TopicPositionLegLost, p.Venue, data(p)
		n.Title = fmt.Sprintf("Leg lost: %s %s leg on %s", e.Symbol, p.Leg, p.Venue)
		if p.Whole {
			n.Body = fmt.Sprintf("The %s leg of %s on %s is gone: the venue holds none of it, while Gembo's records say it "+
				"should. Check the position: the other leg is unhedged until it is closed.", p.Leg, pair, p.Venue)
		} else {
			n.Body = fmt.Sprintf("The %s leg of %s on %s holds less than Gembo's records say: %s contracts are gone and "+
				"%s are left. Check the position.", p.Leg, pair, p.Venue, p.Contracts, p.RemainingContracts)
		}
		dedupe("leg_lost", p.Leg, p.RemainingContracts.String())

	case domain.EventCloseFailed, domain.EventCloseNotSent:
		n.Topic, n.Detail = domain.TopicPositionCloseFailed, payload[domain.ErrorEvent](e).Error
		n.Title = "Close failed: " + e.Symbol
		n.Body = "A close of " + pair + " did not complete, so a venue may still hold some of it. Check the position."
		if e.Kind == domain.EventCloseNotSent {
			n.Title = "Close not sent: " + e.Symbol
			n.Body = "A close of " + pair + " was not sent, so the position is still held. Check the position."
		}
		once("close_failed")

	case domain.EventOrderUnknown:
		p := payload[domain.OrderEvent](e)
		n.Topic, n.Detail = domain.TopicOrderUnknown, p.Error
		n.Data = data(domain.OrderEvent{ClientOrderID: p.ClientOrderID, Outcome: p.Outcome})
		n.Title = "Order result unknown: " + e.Symbol
		n.Body = "An order of " + pair + " was sent and Gembo could not learn what the venue did with it. " +
			"Check the position before doing anything with it."
		dedupe("order_unknown", p.ClientOrderID)

	case domain.EventFailed:
		n.Topic, n.Detail = domain.TopicPositionOpenFailed, payload[domain.ErrorEvent](e).Error
		n.Title = "Open failed: " + e.Symbol
		n.Body = pair + " was not opened, and nothing of it is held."
		dedupe("open_failed")
		return n, weightFailed, true

	case domain.EventRollback:
		p := payload[domain.RollbackEvent](e)
		n.Topic, n.Venue, n.Detail = domain.TopicPositionOpenFailed, venueOf(p.Leg), p.Error
		n.Data = data(domain.RollbackEvent{Leg: p.Leg, Outcome: p.Outcome})
		if p.Outcome == domain.RollbackHeld {
			n.Title = fmt.Sprintf("Leg still held: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
			n.Body = fmt.Sprintf("The open of %s did not complete and %s may still hold some of the %s leg, unhedged. "+
				"Check the position.", pair, n.Venue, p.Leg)
			dedupe("open_held", p.Leg)
			break
		}
		n.Title = "Open rolled back: " + e.Symbol
		n.Body = fmt.Sprintf("The open of %s did not complete: what filled on the %s leg was closed again.", pair, p.Leg)
		dedupe("open_failed")
		return n, weightRolledBack, true

	case domain.EventNotSent:
		p := payload[domain.NotSentEvent](e)
		// Only an open of a position: a deal that waits, or one the API refused,
		// has none, and a close or a size change that was not sent says so with
		// events of its own.
		step := strings.HasPrefix(p.What, "step ")
		if e.PositionID == "" || (p.What != "open" && !step) {
			return n, 0, false
		}
		n.Topic, n.Detail = domain.TopicPositionOpenFailed, p.Detail
		n.Data = data(domain.NotSentEvent{What: p.What, Rule: p.Rule, Code: p.Code})
		n.Title = "Open not sent: " + e.Symbol
		n.Body = fmt.Sprintf("%s was not opened: the order was not sent because %s.", pair, why(p.Rule))
		if step {
			n.Body = fmt.Sprintf("A portion of the open of %s was not sent because %s. What had filled before it is held.",
				pair, why(p.Rule))
		}
		dedupe("open_failed")
		return n, weightNotSent, true

	case domain.EventMarginFailed, domain.EventMarginUnknown:
		p := payload[domain.MarginEvent](e)
		n.Topic, n.Venue, n.Detail = domain.TopicMarginFailed, venueOf(p.Leg), p.Error
		n.Data = data(domain.MarginEvent{TransferID: p.TransferID, Leg: p.Leg, Amount: p.Amount, Unknown: p.Unknown})
		n.Title = fmt.Sprintf("Margin not added: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
		n.Body = fmt.Sprintf("Adding %s of margin to the %s leg of %s failed.", p.Amount, p.Leg, pair)
		if e.Kind == domain.EventMarginUnknown {
			n.Title = fmt.Sprintf("Margin transfer unknown: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
			n.Body = fmt.Sprintf("%s of margin was sent to the %s leg of %s and the venue does not show whether it was added. "+
				"Check the leg before adding more.", p.Amount, p.Leg, pair)
		}
		if p.TransferID != "" {
			dedupe("margin", p.TransferID)
		} else {
			once("margin")
		}

	case domain.EventOpened:
		p := payload[domain.OpenedEvent](e)
		n.Topic, n.Data = domain.TopicPositionOpened, data(p)
		n.Title = "Position opened: " + e.Symbol
		n.Body = pair + " is open."
		if p.Status == domain.PositionStatusPartiallyOpen {
			n.Title = "Position partly opened: " + e.Symbol
			n.Body = pair + " is only partly open. Check the position."
		}
		dedupe("opened")

	case domain.EventClosed:
		p := payload[domain.ClosedEvent](e)
		n.Topic, n.Data = domain.TopicPositionClosed, data(struct {
			CloseReason domain.CloseReason `json:"close_reason"`
		}{p.CloseReason})
		n.Title = "Position closed: " + e.Symbol
		n.Body = fmt.Sprintf("%s was closed: %s.", pair, closedBecause(p.CloseReason))
		if p.CloseReason == domain.CloseReasonStopLoss || p.CloseReason == domain.CloseReasonExitStopLoss {
			n.Severity = domain.SeverityWarning
			n.Title = "Stop-loss: " + e.Symbol
		}
		dedupe("closed")

	case domain.EventTriggered:
		p := payload[domain.TriggeredEvent](e)
		n.Topic, n.Data = domain.TopicDealTriggered, data(p)
		n.Title = "Armed deal triggered: " + e.Symbol
		n.Body = "The conditions of " + pair + " were met and Gembo is opening it."
		dedupe("triggered")

	case domain.EventExpired:
		n.Topic, n.Data = domain.TopicDealExpired, data(payload[domain.ExpiredEvent](e))
		n.Title = "Armed deal expired: " + e.Symbol
		n.Body = "The time of " + pair + " ran out before its conditions were met, and nothing was sent for it."
		dedupe("expired")

	default:
		return n, 0, false
	}
	return n, 0, true
}

// payload is the payload of e, and the zero value of one that cannot be read: a
// message with a gap in it is better than none.
func payload[T any](e domain.NotifiableEvent) T {
	var out T
	if err := json.Unmarshal(e.Payload, &out); err != nil {
		slog.Warn("deal event payload not read", "event", e.ID, "kind", e.Kind, "error", err)
	}
	return out
}

// why says what kept an order from being sent.
func why(rule domain.NotSentRule) string {
	switch rule {
	case domain.RuleOrderGuard:
		return "the order guard refused it"
	case domain.RuleDepth:
		return "the order books were too thin for the max impact, or could not be checked"
	case domain.RuleOrderLimits:
		return "a venue's order limits do not allow that size"
	case domain.RulePriceExceeded:
		return "the price left the range that was set"
	case domain.RuleInterrupted:
		return "position-manager stopped before the first order"
	}
	return "of the check " + string(rule)
}

// closedBecause says why a position was closed.
func closedBecause(reason domain.CloseReason) string {
	switch reason {
	case domain.CloseReasonNormal:
		return "a close was asked for"
	case domain.CloseReasonAutoClose:
		return "one leg was gone, so Gembo closed the other"
	case domain.CloseReasonLiquidated:
		return "a venue liquidated or auto-deleveraged a leg"
	case domain.CloseReasonTargetReached:
		return "its spread reached the target"
	case domain.CloseReasonStopLoss:
		return "its spread reached the stop-loss"
	case domain.CloseReasonTimeout:
		return "it was held for its longest time"
	case domain.CloseReasonExitRule:
		return "an exit rule was met"
	case domain.CloseReasonExitStopLoss:
		return "its spread reached the stop-loss of its exit"
	case domain.CloseReasonExitMaxHold:
		return "it was held for the longest time its exit allows"
	case "":
		return "no reason was recorded"
	}
	return string(reason)
}
