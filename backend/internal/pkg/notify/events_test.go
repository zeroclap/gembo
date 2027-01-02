package notify

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var d = decimal.RequireFromString

// event is a deal event of one position, with id and this payload.
func event(t *testing.T, id int64, kind domain.DealEventKind, payload any) domain.NotifiableEvent {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return domain.NotifiableEvent{
		DealEvent: domain.DealEvent{
			ID: id, DealID: "deal-1", UserID: "user-1", PositionID: "position-1", Kind: kind,
			At: time.Date(2026, 12, 29, 10, 0, int(id%60), 0, time.UTC), Payload: raw,
		},
		Symbol: "BTC/USDT:USDT", LongExchangeID: "bybit", ShortExchangeID: "okx",
	}
}

// secret is what no message may carry: a venue's error with a URL that holds a
// key.
const secret = "okx: GET wss://ws.okx.example/ws/listen-key-123 account 998877 balance 41.5"

// Every kind that a topic covers makes a notification that can be stored, with
// the topic and severity of the design.
func TestEachEventMakesItsNotification(t *testing.T) {
	tests := []struct {
		kind     domain.DealEventKind
		payload  any
		topic    domain.NotificationTopic
		severity domain.Severity
		venue    string
		title    string
	}{
		{domain.EventLiquidation, domain.LiquidationEvent{Leg: "long", Venue: "bybit", Kind: domain.ForcedLiquidation, BaseQty: d("0.5"), Price: d("61000"), VenueOrderID: "o1"},
			domain.TopicPositionLiquidated, domain.SeverityCritical, "bybit", "Liquidation: BTC/USDT:USDT long leg on bybit"},
		{domain.EventLiquidation, domain.LiquidationEvent{Leg: "short", Venue: "okx", Kind: domain.ForcedADL, BaseQty: d("0.5"), Price: d("61000"), VenueOrderID: "o2"},
			domain.TopicPositionLiquidated, domain.SeverityCritical, "okx", "Auto-deleveraging: BTC/USDT:USDT short leg on okx"},
		{domain.EventLegLost, domain.LegLostEvent{Leg: "short", Venue: "okx", Contracts: d("5"), Whole: true},
			domain.TopicPositionLegLost, domain.SeverityCritical, "okx", "Leg lost: BTC/USDT:USDT short leg on okx"},
		{domain.EventCloseFailed, domain.ErrorEvent{Error: secret},
			domain.TopicPositionCloseFailed, domain.SeverityCritical, "", "Close failed: BTC/USDT:USDT"},
		{domain.EventCloseNotSent, domain.ErrorEvent{Error: secret},
			domain.TopicPositionCloseFailed, domain.SeverityCritical, "", "Close not sent: BTC/USDT:USDT"},
		{domain.EventOrderUnknown, domain.OrderEvent{ClientOrderID: "c1", Outcome: domain.OrderOutcomeUnknown, Error: secret},
			domain.TopicOrderUnknown, domain.SeverityCritical, "", "Order result unknown: BTC/USDT:USDT"},
		{domain.EventFailed, domain.ErrorEvent{Error: secret},
			domain.TopicPositionOpenFailed, domain.SeverityWarning, "", "Open failed: BTC/USDT:USDT"},
		{domain.EventRollback, domain.RollbackEvent{Leg: "long", Outcome: domain.RollbackClosed, Error: secret},
			domain.TopicPositionOpenFailed, domain.SeverityWarning, "bybit", "Open rolled back: BTC/USDT:USDT"},
		{domain.EventRollback, domain.RollbackEvent{Leg: "short", Outcome: domain.RollbackHeld, Error: secret},
			domain.TopicPositionOpenFailed, domain.SeverityWarning, "okx", "Leg still held: BTC/USDT:USDT short leg on okx"},
		{domain.EventNotSent, domain.NotSentEvent{What: "open", Rule: domain.RuleOrderGuard, Detail: secret},
			domain.TopicPositionOpenFailed, domain.SeverityWarning, "", "Open not sent: BTC/USDT:USDT"},
		{domain.EventMarginFailed, domain.MarginEvent{TransferID: "t1", Leg: "long", Amount: d("12.5"), Error: secret},
			domain.TopicMarginFailed, domain.SeverityWarning, "bybit", "Margin not added: BTC/USDT:USDT long leg on bybit"},
		{domain.EventMarginUnknown, domain.MarginEvent{TransferID: "t2", Leg: "short", Amount: d("12.5"), Error: secret, Unknown: true},
			domain.TopicMarginFailed, domain.SeverityWarning, "okx", "Margin transfer unknown: BTC/USDT:USDT short leg on okx"},
		{domain.EventMarginDone, domain.MarginEvent{TransferID: "t3", Leg: "long", Amount: d("1"), Auto: true},
			domain.TopicMarginAdded, domain.SeverityInfo, "bybit", "Margin added: BTC/USDT:USDT long leg on bybit"},
		{domain.EventMarginFailed, domain.MarginEvent{TransferID: "t4", Leg: "long", Amount: d("1"), Error: secret, Auto: true},
			domain.TopicMarginFailed, domain.SeverityWarning, "bybit", "Margin not added: BTC/USDT:USDT long leg on bybit"},
		{domain.EventMarginBlocked, domain.MarginBlockedEvent{Leg: "short", Reason: domain.TopUpNoBalance, Detail: secret},
			domain.TopicMarginBlocked, domain.SeverityWarning, "okx", "No margin added: BTC/USDT:USDT short leg on okx"},
		{domain.EventMarginCloseBlocked, domain.MarginCloseBlockedEvent{Leg: "long", Reason: domain.CloseBlockUnreadable, Detail: secret},
			domain.TopicMarginCloseBlocked, domain.SeverityCritical, "bybit", "Not closed in time: BTC/USDT:USDT long leg on bybit"},
		{domain.EventClosed, domain.ClosedEvent{CloseReason: domain.CloseReasonLiquidationRisk},
			domain.TopicPositionClosed, domain.SeverityWarning, "", "Closed before liquidation: BTC/USDT:USDT"},
		{domain.EventOpened, domain.OpenedEvent{Status: domain.PositionStatusOpen},
			domain.TopicPositionOpened, domain.SeverityInfo, "", "Position opened: BTC/USDT:USDT"},
		{domain.EventOpened, domain.OpenedEvent{Status: domain.PositionStatusPartiallyOpen},
			domain.TopicPositionOpened, domain.SeverityInfo, "", "Position partly opened: BTC/USDT:USDT"},
		{domain.EventClosed, domain.ClosedEvent{CloseReason: domain.CloseReasonTargetReached},
			domain.TopicPositionClosed, domain.SeverityInfo, "", "Position closed: BTC/USDT:USDT"},
		{domain.EventClosed, domain.ClosedEvent{CloseReason: domain.CloseReasonStopLoss},
			domain.TopicPositionClosed, domain.SeverityWarning, "", "Stop-loss: BTC/USDT:USDT"},
		{domain.EventTriggered, domain.TriggeredEvent{OfferVersion: "v2:x"},
			domain.TopicDealTriggered, domain.SeverityInfo, "", "Armed deal triggered: BTC/USDT:USDT"},
		{domain.EventExpired, domain.ExpiredEvent{},
			domain.TopicDealExpired, domain.SeverityInfo, "", "Armed deal expired: BTC/USDT:USDT"},
		{domain.EventWorkEnded, domain.WorkEndedEvent{Phase: domain.WorkEntry, Reason: domain.WorkComplete, Exit: true},
			domain.TopicDealEntryEnded, domain.SeverityInfo, "", "Entry complete: BTC/USDT:USDT"},
		{domain.EventWorkEnded, domain.WorkEndedEvent{Phase: domain.WorkExit, Reason: domain.WorkLegFailed},
			domain.TopicDealExitEnded, domain.SeverityWarning, "", "Exit ended: BTC/USDT:USDT"},
	}
	made := map[domain.NotificationTopic]bool{}
	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			got := FromEvents([]domain.NotifiableEvent{event(t, 7, tt.kind, tt.payload)})
			if len(got) != 1 {
				t.Fatalf("made %d notifications", len(got))
			}
			n := got[0].Notification
			made[n.Topic] = true
			if n.Topic != tt.topic || n.Severity != tt.severity || n.Venue != tt.venue || n.Title != tt.title {
				t.Errorf("made %s %s on %q: %q", n.Topic, n.Severity, n.Venue, n.Title)
			}
			if n.UserID != "user-1" || n.DealID != "deal-1" || n.PositionID != "position-1" || n.GroupKey != "deal-1" ||
				n.Symbol != "BTC/USDT:USDT" || n.DedupeKey == "" || n.Body == "" || n.OccurredAt.IsZero() {
				t.Errorf("incomplete: %+v", n)
			}
			if len(got[0].EventIDs) != 1 || got[0].EventIDs[0] != 7 {
				t.Errorf("of events %v", got[0].EventIDs)
			}
			// What may be sent out holds nothing of the venue's error.
			for name, text := range map[string]string{"title": n.Title, "body": n.Body, "data": string(n.Data)} {
				for _, leak := range []string{"listen-key", "998877", "41.5", "ws.okx.example"} {
					if strings.Contains(text, leak) {
						t.Errorf("the %s holds %q: %s", name, leak, text)
					}
				}
			}
			if strings.Contains(n.Detail, "listen-key") {
				t.Errorf("the detail holds the key: %s", n.Detail)
			}
		})
	}
	// Every topic is either made from an event here or raised by what it is about:
	// the guard, the channels (channel.go) and the risk watcher (risk.go).
	raised := []domain.NotificationTopic{
		domain.TopicGuardHalted, domain.TopicGuardResumed, domain.TopicChannelDisabled, domain.TopicChannelTest,
		domain.TopicPositionLiquidationNear, domain.TopicPositionLiquidationClear,
		domain.TopicPositionRiskUnknown, domain.TopicPositionRiskKnown,
		// And the rule watcher (work.go).
		domain.TopicDealRuleClose, domain.TopicDealStuck,
		// And the store, with the change of a move that Gembo sends (transfer.go).
		domain.TopicTransferDone, domain.TopicTransferFailed, domain.TopicTransferUnknown,
	}
	for _, topic := range Topics() {
		if !made[topic] && !slices.Contains(raised, topic) {
			t.Errorf("no event makes %s", topic)
		}
	}
}

func TestEventsThatAreNotNews(t *testing.T) {
	derived := event(t, 1, domain.EventClosed, domain.ClosedEvent{})
	derived.Derived = true
	armedHold := event(t, 2, domain.EventNotSent, domain.NotSentEvent{What: "open", Rule: domain.RuleDepth})
	armedHold.PositionID = "" // a deal that waits, or a refused one
	got := FromEvents([]domain.NotifiableEvent{
		derived, armedHold,
		event(t, 3, domain.EventNotSent, domain.NotSentEvent{What: "adding margin", Rule: domain.RuleOrderGuard}),
		event(t, 4, domain.EventCreated, domain.CreatedEvent{}),
		event(t, 5, domain.EventStep, domain.StepEvent{N: 1}),
		event(t, 6, domain.EventCloseRequested, domain.CloseRequestedEvent{}),
		event(t, 7, domain.EventFeedHeld, domain.FeedEvent{}),
		// Margin an operator asked for is no news to them; automatic margin is.
		event(t, 8, domain.EventMarginDone, domain.MarginEvent{TransferID: "t1", Leg: "long"}),
	})
	if len(got) != 0 {
		t.Errorf("made %+v", got)
	}
}

// What one write says in several events is one message, the one that says why.
func TestAFailedOpenIsOneNotification(t *testing.T) {
	got := FromEvents([]domain.NotifiableEvent{
		event(t, 1, domain.EventRollback, domain.RollbackEvent{Leg: "long", Outcome: domain.RollbackClosed}),
		event(t, 2, domain.EventNotSent, domain.NotSentEvent{What: "step 2", Rule: domain.RuleDepth, Detail: "thin"}),
		event(t, 3, domain.EventFailed, domain.ErrorEvent{Error: "step 2: thin"}),
	})
	if len(got) != 1 {
		t.Fatalf("made %d notifications", len(got))
	}
	n := got[0].Notification
	if n.Title != "Open not sent: BTC/USDT:USDT" || !strings.Contains(n.Body, "too thin") || n.Detail != "thin" {
		t.Errorf("%q: %q, %q", n.Title, n.Body, n.Detail)
	}
	if len(got[0].EventIDs) != 3 {
		t.Errorf("of events %v", got[0].EventIDs)
	}
}

// A leg that is still held is its own message, so that an earlier one about the
// same open does not swallow it.
func TestAHeldLegIsNotMergedAway(t *testing.T) {
	got := FromEvents([]domain.NotifiableEvent{
		event(t, 1, domain.EventNotSent, domain.NotSentEvent{What: "step 2", Rule: domain.RuleDepth}),
		event(t, 2, domain.EventRollback, domain.RollbackEvent{Leg: "long", Outcome: domain.RollbackHeld}),
	})
	if len(got) != 2 || got[0].Notification.DedupeKey == got[1].Notification.DedupeKey {
		t.Errorf("made %+v", got)
	}
}

// What can happen to a deal again is told again, and what is one thing, once.
func TestDedupeKeys(t *testing.T) {
	keys := func(events ...domain.NotifiableEvent) []string {
		var out []string
		for _, made := range FromEvents(events) {
			out = append(out, made.Notification.DedupeKey)
		}
		return out
	}
	twice := keys(
		event(t, 1, domain.EventCloseFailed, domain.ErrorEvent{Error: "a"}),
		event(t, 2, domain.EventCloseFailed, domain.ErrorEvent{Error: "a"}))
	if len(twice) != 2 {
		t.Errorf("two failed closes: %v", twice)
	}
	once := keys(
		event(t, 1, domain.EventOrderUnknown, domain.OrderEvent{ClientOrderID: "c1"}),
		event(t, 2, domain.EventOrderUnknown, domain.OrderEvent{ClientOrderID: "c1"}))
	if len(once) != 1 {
		t.Errorf("one unknown order: %v", once)
	}
	further := keys(
		event(t, 1, domain.EventLegLost, domain.LegLostEvent{Leg: "long", RemainingContracts: d("5")}),
		event(t, 2, domain.EventLegLost, domain.LegLostEvent{Leg: "long", RemainingContracts: d("0")}))
	if len(further) != 2 {
		t.Errorf("a leg lost further: %v", further)
	}
}

func TestAPayloadThatCannotBeReadStillTells(t *testing.T) {
	e := event(t, 1, domain.EventCloseFailed, nil)
	e.Payload = json.RawMessage(`[`)
	if got := FromEvents([]domain.NotifiableEvent{e}); len(got) != 1 || got[0].Notification.Title == "" {
		t.Errorf("made %+v", got)
	}
}

type writer []domain.Notification

func (w *writer) RaiseNotifications(_ context.Context, ns ...domain.Notification) error {
	*w = append(*w, ns...)
	return nil
}

func TestRaisePreparesAndRefuses(t *testing.T) {
	ok := domain.Notification{
		UserID: "u", Topic: domain.TopicDealExpired, DedupeKey: "k",
		Title: "see https://a.example/ws/key\x00", Body: strings.Repeat("é", 2000),
		Data: json.RawMessage(`{"url":"https://b.example/?sig=1","n":1234567890123456789}`),
	}
	var w writer
	if err := Raise(context.Background(), &w, ok); err != nil {
		t.Fatal(err)
	}
	n := w[0]
	if n.Severity != domain.SeverityInfo || n.Title != "see https://a.example/<redacted>" ||
		len(n.Body) > maxBody || !strings.HasSuffix(n.Body, "...") || n.OccurredAt.IsZero() {
		t.Errorf("stored %+v", n)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(n.Data, &data); err != nil {
		t.Fatal(err)
	}
	if string(data["url"]) != `"https://b.example/<redacted>"` && string(data["url"]) != `"https://b.example/\u003credacted\u003e"` ||
		string(data["n"]) != "1234567890123456789" {
		t.Errorf("data %s", n.Data)
	}
	if ok.Title == n.Title {
		t.Error("Raise changed what the caller holds")
	}

	for name, change := range map[string]func(*domain.Notification){
		"no user":       func(n *domain.Notification) { n.UserID = "" },
		"no topic":      func(n *domain.Notification) { n.Topic = "position.moon" },
		"no title":      func(n *domain.Notification) { n.Title = "" },
		"no dedupe key": func(n *domain.Notification) { n.DedupeKey = "" },
		"a long key":    func(n *domain.Notification) { n.DedupeKey = strings.Repeat("k", maxKey+1) },
		"a severity":    func(n *domain.Notification) { n.Severity = "loud" },
	} {
		bad := ok
		change(&bad)
		var w writer
		if err := Raise(context.Background(), &w, ok, bad); err == nil || len(w) != 0 {
			t.Errorf("%s: %v, stored %d", name, err, len(w))
		}
	}
}

func TestHaltAndResume(t *testing.T) {
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	back := at.Add(2 * time.Hour)
	halt := domain.PlatformHalt{
		Kind: domain.HaltMaintenance, Source: domain.HaltByStaff, Message: "We are moving the database",
		Note: "secret-note", StartedBy: "staff@example.test", StartedAt: at, UpdatedAt: at, ExpectedBack: &back,
	}
	changed := halt
	changed.Message, changed.UpdatedAt = "Back soon.", at.Add(time.Minute)
	halted, updated := Halted(halt), HaltUpdated(changed)
	resumed := Resumed(at, at.Add(time.Hour))
	for _, n := range []*domain.Notification{&halted, &updated, &resumed} {
		if err := Prepare(n); err != nil {
			t.Fatal(err)
		}
		if n.Severity != domain.SeverityWarning {
			t.Errorf("%s is %s", n.Topic, n.Severity)
		}
		// A user is told the message, never the note or who halted.
		for _, text := range []string{n.Title, n.Body, n.Detail, string(n.Data)} {
			if strings.Contains(text, "secret-note") || strings.Contains(text, "staff@") {
				t.Errorf("%s holds what is staff's: %s", n.Topic, text)
			}
		}
	}
	want := "We are moving the database. " + haltedFact + " Trading is expected back 29 Dec 2026 12:00 UTC."
	if halted.Body != want {
		t.Errorf("body %q, want %q", halted.Body, want)
	}
	if !strings.HasPrefix(updated.Body, "Back soon. "+haltedFact) {
		t.Errorf("updated body %q", updated.Body)
	}
	if halted.DedupeKey == updated.DedupeKey || halted.DedupeKey == resumed.DedupeKey {
		t.Errorf("keys: %s, %s, %s", halted.DedupeKey, updated.DedupeKey, resumed.DedupeKey)
	}
}
