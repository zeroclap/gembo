package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #371.

func TestRuleWarningDistancesAreKeptPerUser(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)

	got, err := ps.GetRuleWarningDistances(ctx, p.UserID)
	if err != nil || got.Any() {
		t.Fatalf("with none set: %+v %v", got, err)
	}
	set := domain.RuleWarningDistances{FundingAPRPct: decimal.NewNullDecimal(decimal.RequireFromString("5.5"))}
	if err := ps.SetRuleWarningDistances(ctx, p.UserID, set); err != nil {
		t.Fatal(err)
	}
	got, err = ps.GetRuleWarningDistances(ctx, p.UserID)
	if err != nil || !got.FundingAPRPct.Decimal.Equal(set.FundingAPRPct.Decimal) || got.SpreadPct.Valid {
		t.Fatalf("read back %+v %v", got, err)
	}
	set = domain.RuleWarningDistances{SpreadPct: decimal.NewNullDecimal(decimal.RequireFromString("0.05"))}
	if err := ps.SetRuleWarningDistances(ctx, p.UserID, set); err != nil {
		t.Fatal(err)
	}
	all, err := ps.ListRuleWarningDistances(ctx, []string{p.UserID, other})
	if err != nil || len(all) != 1 || all[p.UserID].FundingAPRPct.Valid ||
		!all[p.UserID].SpreadPct.Decimal.Equal(set.SpreadPct.Decimal) {
		t.Fatalf("listed %+v %v", all, err)
	}
}

// What is kept as told of an order was put in the inbox with it, once.
func TestAWorkWatchIsStoredWithWhatItTells(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, true)

	if got, err := ps.ListWorkWatches(ctx, []string{w.ID}); err != nil || len(got) != 0 {
		t.Fatalf("with none: %+v %v", got, err)
	}
	seen := time.Now().UTC().Truncate(time.Microsecond)
	watch := domain.WorkWatch{WorkOrderID: w.ID, UserID: p.UserID, State: domain.WorkWatchState{
		Phase: domain.WorkEntry,
		Rules: []domain.RuleTold{{Text: "spread > 1", Told: true, Times: 1}},
		Held:  domain.HeldTold{Reason: "feed_stale", Seen: &seen, Times: 2},
		Blind: domain.TroubleTold{Since: &seen},
	}}
	n := domain.Notification{ID: "", UserID: p.UserID, Topic: domain.TopicDealStuck, Severity: domain.SeverityWarning,
		Title: "Entry held", Body: "b", DealID: d.ID, GroupKey: d.ID, DedupeKey: "work:" + w.ID + ":entry:held:2",
		OccurredAt: seen}
	for range 2 {
		if err := ps.SaveWorkWatch(ctx, watch, n); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ps.ListWorkWatches(ctx, []string{w.ID})
	if err != nil || len(got) != 1 || got[0].UserID != p.UserID || got[0].State.Phase != domain.WorkEntry ||
		len(got[0].State.Rules) != 1 || got[0].State.Held.Times != 2 || got[0].State.Held.Seen == nil ||
		!got[0].State.Held.Seen.Equal(seen) || got[0].State.Blind.Since == nil {
		t.Fatalf("read back %+v %v", got, err)
	}
	inboxPass(t, ps)
	told := 0
	for _, m := range inbox(t, ps, p.UserID) {
		if m.Topic == domain.TopicDealStuck {
			told++
		}
	}
	if told != 1 {
		t.Errorf("told %d times", told)
	}

	// One that cannot be stored keeps the state as it was.
	watch.State.Held.Times = 3
	bad := n
	bad.DedupeKey, bad.DealID = "other", "not-a-uuid"
	if err := ps.SaveWorkWatch(ctx, watch, bad); err == nil {
		t.Fatal("stored a message that cannot be")
	}
	got, err = ps.ListWorkWatches(ctx, []string{w.ID})
	if err != nil || got[0].State.Held.Times != 2 {
		t.Errorf("state after a failed save: %+v %v", got, err)
	}
}

// The first chunk of rules is told as such, and a cancel before it too.
func TestANotifierKnowsADealHasRules(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, _ := armedWithRules(t, ps, p, false)
	cancelled, err := ps.CancelDeal(ctx, p.UserID, d.ID, domain.DealEvent{
		Kind: domain.EventCancelled, At: time.Now().UTC(), V: domain.DealEventVersion,
		Actor:   domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID},
		Payload: []byte(`{"reason":"` + domain.CancelledBeforeEntry + `"}`),
	})
	if err != nil || !cancelled {
		t.Fatalf("cancelled %v %v", cancelled, err)
	}
	inboxPass(t, ps)
	var found bool
	for _, n := range inbox(t, ps, p.UserID) {
		found = found || (n.Topic == domain.TopicDealEntryEnded && n.DealID == d.ID)
	}
	if !found {
		t.Errorf("inbox %+v", inbox(t, ps, p.UserID))
	}
}
