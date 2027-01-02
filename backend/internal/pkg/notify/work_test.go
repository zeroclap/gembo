package notify

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func null(s string) decimal.NullDecimal { return decimal.NewNullDecimal(d(s)) }

// made is the one notification of an event, or nil.
func made(t *testing.T, e domain.NotifiableEvent) *domain.Notification {
	t.Helper()
	got := FromEvents([]domain.NotifiableEvent{e})
	if len(got) == 0 {
		return nil
	}
	if len(got) != 1 {
		t.Fatalf("made %d", len(got))
	}
	return &got[0].Notification
}

func says(t *testing.T, n *domain.Notification, want ...string) {
	t.Helper()
	if n == nil {
		t.Fatal("nothing made")
	}
	for _, w := range want {
		if !strings.Contains(n.Body, w) {
			t.Errorf("%q does not say %q: %s", n.Title, w, n.Body)
		}
	}
}

// The end of an entry says what filled, at which spread and funding, which rule
// sent it, and what happens now.
func TestAnEndedEntryOrExitSaysWhatFilled(t *testing.T) {
	summary := &domain.WorkSummary{BaseQty: d("0.3"), Chunks: 3, SpreadPct: null("0.12345678"),
		FundingAPRPct: null("34.5678"), Rule: 2, RuleText: "spread >= 0.1"}
	says(t, made(t, event(t, 1, domain.EventWorkEnded, domain.WorkEndedEvent{
		Phase: domain.WorkEntry, Reason: domain.WorkComplete, Exit: true, Summary: summary})),
		"by rules is complete", "Entered 0.3 in 3 chunks at a spread of 0.1235%", "funding 34.57% APR at the first fill",
		"Rule 2 (spread >= 0.1) sent the last chunk", "exit rules are now watching")

	says(t, made(t, event(t, 1, domain.EventWorkEnded, domain.WorkEndedEvent{
		Phase: domain.WorkEntry, Reason: domain.WorkExpired, Summary: summary})),
		"ran out of time", "The position is held, and nothing more is sent by itself")

	n := made(t, event(t, 1, domain.EventWorkEnded, domain.WorkEndedEvent{
		Phase: domain.WorkEntry, Reason: domain.WorkExpired, Summary: &domain.WorkSummary{}}))
	says(t, n, "Nothing was entered")
	if strings.Contains(n.Body, "held") {
		t.Errorf("says something is held: %s", n.Body)
	}

	says(t, made(t, event(t, 1, domain.EventWorkEnded, domain.WorkEndedEvent{
		Phase: domain.WorkExit, Reason: domain.WorkKeptAtMaxHold,
		Summary: &domain.WorkSummary{BaseQty: d("0.1"), Chunks: 1, Trigger: domain.ChunkByMaxHold}})),
		"stopped at its longest holding time", "The exit closed 0.1 in 1 chunk.", "close it yourself")
}

func TestAClosedPositionSaysWhatItsExitClosed(t *testing.T) {
	work := &domain.WorkSummary{BaseQty: d("0.3"), Chunks: 2, SpreadPct: null("0.05"), FundingAPRPct: null("-3"),
		Trigger: domain.ChunkByStopLoss}
	n := made(t, event(t, 1, domain.EventClosed, domain.ClosedEvent{CloseReason: domain.CloseReasonExitStopLoss, Work: work}))
	says(t, n, "reached the stop-loss of its exit", "The exit closed 0.3 in 2 chunks at a spread of 0.05%",
		"funding -3% APR at its end", "The stop-loss sent the last order")
	var data struct {
		CloseReason domain.CloseReason  `json:"close_reason"`
		Work        *domain.WorkSummary `json:"work"`
	}
	if err := json.Unmarshal(n.Data, &data); err != nil || data.Work == nil || !data.Work.BaseQty.Equal(d("0.3")) {
		t.Errorf("data %s: %v", n.Data, err)
	}
	// A close that no rules made says nothing of an exit.
	n = made(t, event(t, 1, domain.EventClosed, domain.ClosedEvent{CloseReason: domain.CloseReasonNormal}))
	if strings.Contains(n.Body, "exit") || strings.Contains(string(n.Data), "work") {
		t.Errorf("%s: %s", n.Body, n.Data)
	}
}

// A cancel before anything was sent is told of an entry by rules alone.
func TestACancelledEntryByRulesIsTold(t *testing.T) {
	cancelled := event(t, 1, domain.EventCancelled, domain.CancelledEvent{Reason: domain.CancelledBeforeEntry})
	cancelled.PositionID, cancelled.HasRules = "", true
	n := made(t, cancelled)
	says(t, n, "cancelled before anything was sent")
	if n.Topic != domain.TopicDealEntryEnded {
		t.Errorf("topic %s", n.Topic)
	}
	cancelled.HasRules = false
	if n := made(t, cancelled); n != nil {
		t.Errorf("a plain armed deal told %+v", n)
	}
	deleted := event(t, 1, domain.EventCancelled, domain.CancelledEvent{})
	deleted.HasRules = true
	if n := made(t, deleted); n != nil {
		t.Errorf("a removed pending position told %+v", n)
	}
}

func TestTheFirstChunkOfRulesIsNotAnArmedDeal(t *testing.T) {
	e := event(t, 1, domain.EventTriggered, domain.TriggeredEvent{})
	e.HasRules = true
	n := made(t, e)
	says(t, n, "An entry rule of")
	if n.Title != "Entry started: BTC/USDT:USDT" || n.Topic != domain.TopicDealTriggered {
		t.Errorf("%s %q", n.Topic, n.Title)
	}
}

func TestMessagesOfAWaitingOrder(t *testing.T) {
	at := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	entry := WorkOrder{UserID: "u", DealID: "deal-1", Symbol: "BTC/USDT:USDT", LongVenue: "bybit",
		ShortVenue: "okx", Phase: domain.WorkEntry}
	exit := entry
	exit.Phase, exit.PositionID = domain.WorkExit, "position-1"
	prepared := func(n domain.Notification) *domain.Notification {
		t.Helper()
		if err := Prepare(&n); err != nil {
			t.Fatal(err)
		}
		if n.UserID != "u" || n.DealID != "deal-1" || n.GroupKey != "deal-1" || n.DedupeKey == "" {
			t.Errorf("incomplete: %+v", n)
		}
		return &n
	}

	n := prepared(RuleClose(entry, 1, "spread > 0.1 and funding_apr > 5", []RuleFigure{
		{Figure: domain.FigureSpread, Op: domain.OpAbove, Limit: d("0.1"), Value: null("0.081234567")},
		{Figure: domain.FigureFundingAPR, Op: domain.OpAbove, Limit: d("5"), Value: null("7"), Met: true},
	}, "k", at))
	says(t, n, "Rule 1 of the entry", "spread > 0.1 (now 0.0812)", "funding_apr > 5 (now 7, holds)",
		"Nothing is sent until it holds")
	if n.Topic != domain.TopicDealRuleClose || n.Severity != domain.SeverityInfo || n.Title != "Entry rule close: BTC/USDT:USDT" {
		t.Errorf("%s %s %q", n.Topic, n.Severity, n.Title)
	}

	// What was said of a hold stays in the inbox.
	n = prepared(Stuck(entry, "order_guard/max_leg_notional_usd", secret, at, "k", at))
	says(t, n, "holds, but nothing is being sent", "cap max_leg_notional_usd")
	if n.Title != "Entry held: BTC/USDT:USDT" || n.Severity != domain.SeverityWarning ||
		strings.Contains(n.Body+string(n.Data), "998877") || !strings.Contains(n.Detail, "998877") {
		t.Errorf("%s %q: %s %s / %s", n.Severity, n.Title, n.Body, n.Data, n.Detail)
	}
	for reason, words := range map[string]string{
		"order_guard/path_off":       "switch for it is off",
		"order_guard/kill_switch":    "kill switch is on",
		"order_guard/trading_paused": "you paused your trading",
		"order_guard/dry_run":        "dry-run",
		"order_guard/no_price":       "order guard refuses it",
		"credential/long":            "credential cannot be used",
		"order_limits":               "order limits",
		"close_failed":               "a close of the position failed",
		"feed_stale":                 "position feed is not current",
	} {
		says(t, prepared(Stuck(exit, reason, "", at, "k", at)), words)
	}

	n = prepared(Overdue(exit, domain.ChunkByStopLoss, "order_guard/path_off", "", null("0.91"), null("0.5"), "k", at))
	says(t, n, "reached the stop-loss", "exit spread 0.91%, stop-loss 0.5%", "because the order guard's switch",
		"gembo positions show position-1")
	if n.Severity != domain.SeverityCritical || n.Title != "Stop-loss not closed: BTC/USDT:USDT" {
		t.Errorf("%s %q", n.Severity, n.Title)
	}
	n = prepared(Overdue(exit, domain.ChunkByMaxHold, "", "", decimal.NullDecimal{}, decimal.NullDecimal{}, "k", at))
	says(t, n, "held for the longest time", "is still open. Check")
	if n.Severity != domain.SeverityWarning {
		t.Errorf("max hold is %s", n.Severity)
	}

	unknown := []UnknownFigure{{Figure: domain.FigureSpread, Why: "quote_unusable"}}
	n = prepared(Blind(entry, unknown, false, "k", at))
	says(t, n, "spread is unknown (quote_unusable)", "Nothing is sent")
	if n.Severity != domain.SeverityWarning || n.Topic != domain.TopicDealStuck {
		t.Errorf("%s %s", n.Severity, n.Topic)
	}
	n = prepared(Blind(exit, unknown, true, "k", at))
	says(t, n, "stop-loss is not being checked")
	if n.Severity != domain.SeverityCritical {
		t.Errorf("an unchecked stop-loss is %s", n.Severity)
	}
}
