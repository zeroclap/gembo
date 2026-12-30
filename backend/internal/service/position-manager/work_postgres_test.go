package positionmanager

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	"github.com/zeroclap/gembo/internal/store"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// A rules deal from arm to flat on the real store, with the notifier's pass over
// what it wrote: the inbox says the rule was close, the entry what it filled and
// the close what the exit did (issue #371). Needs PostgreSQL
// (GEMBO_TEST_DATABASE_URL).
func TestARulesDealFromArmToFlatFillsTheInbox(t *testing.T) {
	ctx := context.Background()
	ps, err := pgstore.New(ctx, startuptest.Database(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ps.Close)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(ps.RunMigrations())
	user := &domain.User{Email: "rules@example.test", PasswordHash: "unused"}
	must(ps.CreateUser(ctx, user))
	credential := func(venue string) string {
		c := &domain.ExchangeCredential{
			UserID: user.ID, ExchangeID: venue, Title: venue, APIKey: "test-key", APISecret: "test-secret",
		}
		must(ps.CreateExchangeCredential(ctx, c))
		return c.ID
	}

	v := newVenues()
	tr := newTestTrader(ps, v.bybit, v.okx)
	tr.cfg.MarginMode = "isolated"
	setGuard(tr, openSettings())
	tr.armed, tr.work, tr.ruleWatch = newArmedEntries(ps), newWorkOrders(ps), ps
	tr.work.holdBackoff, tr.work.bookBackoff, tr.work.bookSpacing = 0, 0, 0

	trade := pendingPosition("", domain.SizeTypeQuantity, "0.01", "", 0)
	d := armedDeal(trade, func(r *domain.DealRequest, _ *domain.DealBounds) {
		r.LongCredentialID, r.ShortCredentialID = credential("bybit"), credential("okx")
	})
	actor := domain.Actor{Kind: domain.ActorOperator, UserID: user.ID}
	d.ID, d.UserID, d.CreatedBy, d.Bounds = "", user.ID, actor, nil
	d.OfferAtCreate = domain.Offer{Schema: domain.OfferSchemaV1, Key: d.OpportunityKey, Absent: domain.OfferGone}
	order := &domain.WorkOrder{
		Phase: domain.WorkEntry, State: domain.WorkWaiting, CreatedBy: actor,
		Entry: &domain.EntryTerms{
			Rules: []domain.Rule{rule(domain.FigureSpread, domain.OpAbove, "0.1")}, ChunkSize: dec("0.004"),
			MaxImpactPct: dec("0.5"), ExpiresAt: time.Now().Add(time.Hour),
		},
		Exit: &domain.ExitTerms{
			Rules:    []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")},
			SizeType: domain.SizeTypeQuantity,
		},
	}
	armed, err := ps.CreateArmedWorkDeal(ctx, d, order, domain.DealEvent{Kind: domain.EventArmed,
		At: time.Now().UTC(), Actor: actor, V: domain.DealEventVersion, Payload: json.RawMessage(`{}`)}, 10)
	if err != nil || !armed {
		t.Fatalf("armed %v: %v", armed, err)
	}
	must(ps.SetRuleWarningDistances(ctx, user.ID, domain.RuleWarningDistances{SpreadPct: decNull("0.05")}))

	w := &workTest{t: t, tr: tr, ms: tr.marketStore.(*mockMarketStore), v: v}
	w.eval = newWorkEvaluator(tr)
	w.eval.open = nil
	watcher := newRuleWatcher(tr)
	now := func() *domain.WorkOrder {
		t.Helper()
		got, err := ps.GetWorkOrder(ctx, user.ID, order.ID)
		if err != nil || got == nil {
			t.Fatalf("work order: %v", err)
		}
		return got
	}

	// Short of the entry rule, within the distance: told once however often it
	// is looked at.
	w.quotes("49999", "50001", "50041", "50043")
	w.tick()
	watcher.check(ctx)
	watcher.check(ctx)

	w.wide()
	for range 3 {
		w.tick()
	}
	if got := now(); got.Phase != domain.WorkExit || got.EntryEndReason != domain.WorkComplete {
		t.Fatalf("after the entry: %s/%s %q, held by %q %s", got.Phase, got.State, got.EntryEndReason,
			got.HoldReason, got.HoldDetail)
	}
	w.converged()
	w.tick()
	if got := now(); got.State != domain.WorkEnded {
		t.Fatalf("after the exit: %s/%s, held by %q %s", got.Phase, got.State, got.HoldReason, got.HoldDetail)
	}

	for range 2 {
		if _, err := ps.NotifyPass(ctx, 100, notify.FromEvents); err != nil {
			t.Fatal(err)
		}
	}
	page, err := ps.ListNotifications(ctx, user.ID, store.NotificationQuery{Limit: 100})
	must(err)
	told := map[domain.NotificationTopic][]domain.Notification{}
	for _, n := range page.Notifications {
		told[n.Topic] = append(told[n.Topic], n)
	}
	for topic, says := range map[domain.NotificationTopic]string{
		domain.TopicDealRuleClose:  "Rule 1 of the entry",
		domain.TopicDealTriggered:  "An entry rule of",
		domain.TopicDealEntryEnded: "Entered 0.01 in 3 chunks",
		domain.TopicPositionClosed: "The exit closed 0.01 in 1 chunk",
	} {
		if got := told[topic]; len(got) != 1 || !strings.Contains(got[0].Body, says) || got[0].DealID != d.ID {
			t.Errorf("%s: %+v, want one that says %q", topic, got, says)
		}
	}
	if got := told[domain.TopicDealExitEnded]; len(got) != 0 {
		t.Errorf("the end of the exit is told twice: %+v", got)
	}
}
