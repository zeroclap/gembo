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

	case domain.EventMarginDone:
		p := payload[domain.MarginEvent](e)
		// An operator's own margin needs no message: an automatic one does.
		if !p.Auto {
			return n, 0, false
		}
		n.Topic, n.Venue = domain.TopicMarginAdded, venueOf(p.Leg)
		n.Data = data(domain.MarginEvent{TransferID: p.TransferID, Leg: p.Leg, Amount: p.Amount, Auto: true})
		n.Title = fmt.Sprintf("Margin added: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
		n.Body = fmt.Sprintf("The %s leg of %s came close to liquidation, so %s of margin was added to it.",
			p.Leg, pair, p.Amount)
		dedupe("margin", p.TransferID)

	case domain.EventMarginFailed, domain.EventMarginUnknown:
		p := payload[domain.MarginEvent](e)
		n.Topic, n.Venue, n.Detail = domain.TopicMarginFailed, venueOf(p.Leg), p.Error
		n.Data = data(domain.MarginEvent{TransferID: p.TransferID, Leg: p.Leg, Amount: p.Amount, Unknown: p.Unknown,
			Auto: p.Auto})
		by := ""
		if p.Auto {
			by = " by itself"
		}
		n.Title = fmt.Sprintf("Margin not added: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
		n.Body = fmt.Sprintf("Adding %s of margin%s to the %s leg of %s failed.", p.Amount, by, p.Leg, pair)
		if e.Kind == domain.EventMarginUnknown {
			n.Title = fmt.Sprintf("Margin transfer unknown: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
			n.Body = fmt.Sprintf("%s of margin was sent%s to the %s leg of %s and the venue does not show whether it was "+
				"added. Check the leg before adding more.", p.Amount, by, p.Leg, pair)
			if p.Auto {
				n.Body += " Nothing more is added to it by itself until you have."
			}
		}
		if p.TransferID != "" {
			dedupe("margin", p.TransferID)
		} else {
			once("margin")
		}

	case domain.EventMarginBlocked:
		p := payload[domain.MarginBlockedEvent](e)
		n.Topic, n.Venue, n.Detail = domain.TopicMarginBlocked, venueOf(p.Leg), p.Detail
		n.Data = data(domain.MarginBlockedEvent{Leg: p.Leg, Reason: p.Reason, DistancePct: p.DistancePct,
			Needed: p.Needed})
		n.Title = fmt.Sprintf("No margin added: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
		n.Body = fmt.Sprintf("The %s leg of %s needs margin and none was added: %s.", p.Leg, pair, p.Reason.Words())
		if p.DistancePct.Valid {
			n.Body += fmt.Sprintf(" It was %s%% from liquidation.", p.DistancePct.Decimal)
		}
		// Each is written once for a reason of an episode.
		once("margin_blocked")

	case domain.EventMarginCloseBlocked:
		p := payload[domain.MarginCloseBlockedEvent](e)
		n.Topic, n.Venue, n.Detail = domain.TopicMarginCloseBlocked, venueOf(p.Leg), p.Detail
		n.Data = data(domain.MarginCloseBlockedEvent{Leg: p.Leg, Reason: p.Reason, DistancePct: p.DistancePct,
			ClosePct: p.ClosePct})
		n.Title = fmt.Sprintf("Not closed in time: %s %s leg on %s", e.Symbol, p.Leg, n.Venue)
		n.Body = fmt.Sprintf("The %s leg of %s is at the level that closes it, and the position was not closed: %s.",
			p.Leg, pair, p.Reason.Words())
		if p.DistancePct.Valid {
			n.Body += fmt.Sprintf(" It was %s%% from liquidation.", p.DistancePct.Decimal)
		}
		n.Body += " Check the position and close it yourself if you have to."
		// Each is written once for a reason of an episode.
		once("margin_close_blocked")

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
			CloseReason domain.CloseReason  `json:"close_reason"`
			Work        *domain.WorkSummary `json:"work,omitempty"`
		}{p.CloseReason, p.Work})
		n.Title = "Position closed: " + e.Symbol
		n.Body = fmt.Sprintf("%s was closed: %s.", pair, closedBecause(p.CloseReason))
		if p.Work != nil {
			n.Body += filled(p.Work, domain.WorkExit)
		}
		if p.CloseReason == domain.CloseReasonStopLoss || p.CloseReason == domain.CloseReasonExitStopLoss {
			n.Severity = domain.SeverityWarning
			n.Title = "Stop-loss: " + e.Symbol
		}
		if p.CloseReason == domain.CloseReasonLiquidationRisk {
			n.Severity = domain.SeverityWarning
			n.Title = "Closed before liquidation: " + e.Symbol
		}
		dedupe("closed")

	case domain.EventTriggered:
		p := payload[domain.TriggeredEvent](e)
		n.Topic, n.Data = domain.TopicDealTriggered, data(p)
		n.Title = "Armed deal triggered: " + e.Symbol
		n.Body = "The conditions of " + pair + " were met and Gembo is opening it."
		if e.HasRules {
			n.Title = "Entry started: " + e.Symbol
			n.Body = "An entry rule of " + pair + " held and Gembo is sending the first chunk."
		}
		dedupe("triggered")

	case domain.EventWorkEnded:
		p := payload[domain.WorkEndedEvent](e)
		n.Data = data(p)
		n.Topic, n.Title, n.Body = workEnded(p, e.Symbol, pair)
		if needsALook(p.Reason) {
			n.Severity = domain.SeverityWarning
		}
		// An order's side ends once, and another order of the deal can end too.
		once("work_ended")

	case domain.EventCancelled:
		// An entry by rules that was cancelled before it sent anything has no
		// position and no work_ended of its own.
		if !e.HasRules || payload[domain.CancelledEvent](e).Reason != domain.CancelledBeforeEntry {
			return n, 0, false
		}
		n.Topic = domain.TopicDealEntryEnded
		n.Title = "Entry cancelled: " + e.Symbol
		n.Body = "The entry of " + pair + " by rules was cancelled before anything was sent."
		dedupe("cancelled")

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
	case domain.CloseReasonLiquidationRisk:
		return "a leg was close to liquidation, so Gembo closed both"
	case "":
		return "no reason was recorded"
	}
	return string(reason)
}

// workEnded is the topic, title and body of the end of one side of an order.
func workEnded(p domain.WorkEndedEvent, symbol, pair string) (domain.NotificationTopic, string, string) {
	side, topic := "entry", domain.TopicDealEntryEnded
	if p.Phase == domain.WorkExit {
		side, topic = "exit", domain.TopicDealExitEnded
	}
	title := fmt.Sprintf("%s ended: %s", capitalized(side), symbol)
	if p.Reason == domain.WorkComplete {
		title = fmt.Sprintf("%s complete: %s", capitalized(side), symbol)
	}
	body := fmt.Sprintf("The %s of %s by rules %s.", side, pair, endedBecause(p.Reason))
	held := false
	if p.Summary != nil {
		held = p.Summary.BaseQty.IsPositive()
		body += filled(p.Summary, p.Phase)
		if !held && p.Phase == domain.WorkEntry {
			body += " Nothing was entered."
		}
	}
	switch {
	case p.Exit:
		body += " Its exit rules are now watching."
	case p.Phase == domain.WorkExit:
		body += " The position is held: close it yourself, or set new exit rules."
	case held:
		body += " The position is held, and nothing more is sent by itself."
	}
	return topic, title, body
}

// filled is what one side of an order had filled, as sentences of a body, and
// nothing when it had filled nothing.
func filled(s *domain.WorkSummary, phase domain.WorkPhase) string {
	if !s.BaseQty.IsPositive() {
		return ""
	}
	verb, fundingAt := "Entered", "at the first fill"
	if phase == domain.WorkExit {
		verb, fundingAt = "The exit closed", "at its end"
	}
	out := fmt.Sprintf(" %s %s in %s", verb, s.BaseQty, chunks(s.Chunks))
	if s.SpreadPct.Valid {
		out += fmt.Sprintf(" at a spread of %s%%", s.SpreadPct.Decimal.Round(4))
	}
	if s.FundingAPRPct.Valid {
		out += fmt.Sprintf(", funding %s%% APR %s", s.FundingAPRPct.Decimal.Round(2), fundingAt)
	}
	out += "."
	switch {
	case s.Rule > 0:
		out += fmt.Sprintf(" Rule %d (%s) sent the last chunk.", s.Rule, s.RuleText)
	case s.Trigger == domain.ChunkByStopLoss:
		out += " The stop-loss sent the last order."
	case s.Trigger == domain.ChunkByMaxHold:
		out += " The longest holding time sent the last order."
	}
	return out
}

func chunks(n int) string {
	if n == 1 {
		return "1 chunk"
	}
	return fmt.Sprintf("%d chunks", n)
}

// endedBecause says how one side of an order ended.
func endedBecause(reason string) string {
	switch reason {
	case domain.WorkComplete:
		return "is complete"
	case domain.WorkCancelled:
		return "was cancelled"
	case domain.WorkExpired:
		return "ran out of time"
	case domain.WorkLegFailed:
		return "stopped, because one leg of a chunk did not fill as the other did"
	case domain.WorkUnknownOrder:
		return "stopped, because the result of an order is unknown"
	case domain.WorkInterrupted:
		return "stopped, because position-manager stopped during a chunk"
	case domain.WorkPositionReduced:
		return "stopped, because the position holds less than it had filled"
	case domain.WorkRemainderSmall:
		return "stopped, because what is left is below the venues' smallest order"
	case domain.WorkKeptAtMaxHold:
		return "stopped at its longest holding time and left the position"
	case domain.WorkFailed:
		return "failed"
	}
	return "ended: " + reason
}

// needsALook reports whether an end left something for the user to check.
func needsALook(reason string) bool {
	switch reason {
	case domain.WorkLegFailed, domain.WorkUnknownOrder, domain.WorkInterrupted, domain.WorkPositionReduced,
		domain.WorkFailed:
		return true
	}
	return false
}

func capitalized(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
