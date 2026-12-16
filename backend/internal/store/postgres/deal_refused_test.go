package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealreport"
	"github.com/zeroclap/gembo/internal/pkg/dealtrace"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #215:
// refused deals.

// refusedAt is a refused deal of userID, and its not_sent event at at.
func refusedAt(userID string, at time.Time) (*domain.Deal, domain.DealEvent) {
	d := &domain.Deal{
		UserID: userID, OpportunityKey: "funding|BTC/USDT:USDT|gate|okx", Strategy: domain.ArbitrageTypeFunding,
		Origin: domain.DealOriginOperator,
		OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: "funding|BTC/USDT:USDT|gate|okx",
			Absent: domain.OfferGone, ReadAt: at},
		OfferShown: &domain.Offer{Schema: domain.OfferSchemaV1, Version: "v1:shown"},
		OfferDrift: &domain.OfferDrift{ShownAgeMs: new(int64)},
		Request:    json.RawMessage(`{"symbol":"BTC/USDT:USDT"}`),
		Bounds:     json.RawMessage(`{"min_net_apr":"12"}`),
		CreatedBy:  domain.Actor{Kind: domain.ActorOperator, UserID: userID, TokenID: "jti"},
	}
	e := domain.DealEvent{
		UserID: userID, At: at, Kind: domain.EventNotSent, Actor: d.CreatedBy, V: domain.DealEventVersion,
		Payload: json.RawMessage(`{"what":"open","rule":"offer","code":"offer_gone","detail":"gone"}`),
	}
	return d, e
}

// keepRefused stores one refused deal and reports whether it was.
func keepRefused(t *testing.T, ps *pgstore.Store, userID string, at time.Time, key string, perDay int) bool {
	t.Helper()
	d, e := refusedAt(userID, at)
	kept, err := ps.CreateRefusedDeal(context.Background(), d, e, key, perDay)
	if err != nil {
		t.Fatal(err)
	}
	return kept
}

func TestARefusedDealIsStoredWithItsEventAndNoPosition(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	at := time.Date(2026, 3, 1, 12, 30, 0, 123456789, time.UTC)
	d, e := refusedAt(p.UserID, at)

	kept, err := ps.CreateRefusedDeal(ctx, d, e, "key", 5)

	if err != nil || !kept || d.ID == "" {
		t.Fatalf("kept %v, id %q: %v", kept, d.ID, err)
	}
	stored := at.Truncate(time.Microsecond)
	got := dealOf(t, ps, p.UserID, d.ID)
	if got.State != domain.DealStateFailed || got.EndReason != domain.DealEndRefused || got.PositionID != "" ||
		!got.CreatedAt.Equal(stored) || got.EndedAt == nil || !got.EndedAt.Equal(stored) {
		t.Errorf("deal %+v", got)
	}
	if got.OfferAtCreate.Absent != domain.OfferGone || got.OfferShown == nil || got.OfferDrift == nil ||
		got.CreatedBy != d.CreatedBy || !sameJSON(t, got.Bounds, `{"min_net_apr":"12"}`) ||
		!sameJSON(t, got.Request, `{"symbol":"BTC/USDT:USDT"}`) {
		t.Errorf("what it keeps: %+v", got)
	}
	events := eventsOf(t, ps, p.UserID, d.ID)
	if len(events) != 1 || events[0].Kind != domain.EventNotSent || events[0].DealID != d.ID ||
		events[0].PositionID != "" || !events[0].At.Equal(stored) || !sameJSON(t, events[0].Payload, string(e.Payload)) {
		t.Errorf("events %+v", events)
	}
	// It cannot be cancelled, and nobody else reads it.
	cancelled := domain.DealEvent{At: stored, Kind: domain.EventCancelled, V: 1}
	if done, err := ps.CancelDeal(ctx, p.UserID, d.ID, cancelled); err != nil || done {
		t.Errorf("cancelled %v, %v", done, err)
	}
	if rec, err := ps.ReadDeal(ctx, "00000000-0000-4000-8000-000000000001", d.ID); err != nil || rec != nil {
		t.Errorf("another user's: %+v, %v", rec, err)
	}
}

func TestRefusedDealsAreBounded(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	other := &domain.User{Email: "other@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	const perDay = 3

	// The same refusal is kept once, however often it comes back.
	if !keepRefused(t, ps, p.UserID, day.Add(time.Hour), "a", perDay) {
		t.Fatal("the first was not kept")
	}
	for range 3 {
		if keepRefused(t, ps, p.UserID, day.Add(2*time.Hour), "a", perDay) {
			t.Fatal("a repeat was kept")
		}
	}
	// Another one is, up to the cap of the UTC day, its first and last instant
	// included.
	if !keepRefused(t, ps, p.UserID, day, "b", perDay) || !keepRefused(t, ps, p.UserID, day.Add(24*time.Hour-time.Microsecond), "c", perDay) {
		t.Fatal("not kept below the cap")
	}
	if keepRefused(t, ps, p.UserID, day.Add(3*time.Hour), "d", perDay) {
		t.Fatal("kept over the cap")
	}
	// The next day, the day before and another user have their own.
	if !keepRefused(t, ps, p.UserID, day.Add(24*time.Hour), "d", perDay) ||
		!keepRefused(t, ps, p.UserID, day.Add(-time.Microsecond), "e", perDay) ||
		!keepRefused(t, ps, other.ID, day.Add(time.Hour), "a", perDay) {
		t.Fatal("not kept in a day or for a user that is not full")
	}
	records, err := ps.ReadDeals(ctx, p.UserID, domain.DealFilter{From: day, Before: day.Add(24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's own deal was made today, not on that day.
	if len(records) != perDay {
		t.Errorf("%d refused deals of the day, want %d", len(records), perDay)
	}
}

func TestRefusalsAtOnceDoNotPassTheCap(t *testing.T) {
	ps, p := ordersFixture(t)
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	const perDay, tries = 5, 40

	var kept atomic.Int32
	var wg sync.WaitGroup
	for i := range tries {
		wg.Go(func() {
			d, e := refusedAt(p.UserID, at)
			ok, err := ps.CreateRefusedDeal(context.Background(), d, e, fmt.Sprintf("key-%d", i), perDay)
			if err != nil {
				t.Error(err)
			}
			if ok {
				kept.Add(1)
			}
		})
	}
	wg.Wait()

	if kept.Load() != perDay {
		t.Errorf("%d kept, want %d", kept.Load(), perDay)
	}
}

// An open that position-manager does not send ends its deal as refused, in the
// write that fails the position.
func TestAFailedPositionWithNothingSentEndsRefused(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		events []domain.DealEventKind
		reason string
	}{
		"not sent":                 {[]domain.DealEventKind{domain.EventNotSent, domain.EventFailed}, domain.DealEndRefused},
		"a step not sent":          {[]domain.DealEventKind{domain.EventStep, domain.EventNotSent, domain.EventFailed}, domain.DealEndRefused},
		"refused by the venue":     {[]domain.DealEventKind{domain.EventStep, domain.EventFailed}, ""},
		"a leg had to be undone":   {[]domain.DealEventKind{domain.EventNotSent, domain.EventRollback, domain.EventFailed}, ""},
		"a failure with one event": {[]domain.DealEventKind{domain.EventFailed}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			ps, p := ordersFixture(t)
			p.Status, p.ErrorMessage = domain.PositionStatusFailed, "open not sent"
			events := make([]domain.DealEvent, len(tc.events))
			for i, k := range tc.events {
				events[i] = dealEventFor(p, k)
			}

			if err := ps.UpdatePosition(ctx, p, events...); err != nil {
				t.Fatal(err)
			}

			d := dealOf(t, ps, p.UserID, p.DealID)
			if d.State != domain.DealStateFailed || d.EndReason != tc.reason || d.EndedAt == nil {
				t.Fatalf("deal %s ended for %q at %v, want failed for %q", d.State, d.EndReason, d.EndedAt, tc.reason)
			}
			// What is written of the failed position later keeps why it ended.
			ended := *d.EndedAt
			if err := ps.UpdatePosition(ctx, p, dealEventFor(p, domain.EventFeedReleased)); err != nil {
				t.Fatal(err)
			}
			if d = dealOf(t, ps, p.UserID, p.DealID); d.EndReason != tc.reason || !d.EndedAt.Equal(ended) {
				t.Errorf("after a later write: %q at %v", d.EndReason, d.EndedAt)
			}
		})
	}
}

// A position that is not failed gets no reason from a not_sent event.
func TestAHeldPositionWithSomethingNotSentIsNotRefused(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	p.Status = domain.PositionStatusOpen

	if err := ps.UpdatePosition(ctx, p, dealEventFor(p, domain.EventNotSent), dealEventFor(p, domain.EventOpened)); err != nil {
		t.Fatal(err)
	}

	if d := dealOf(t, ps, p.UserID, p.DealID); d.State != domain.DealStateHeld || d.EndReason != "" {
		t.Errorf("deal %s ended for %q", d.State, d.EndReason)
	}
}

// Both kinds of refused deal, read back from the store, are counted and named in
// a report and are in no other figure, the stored zero P&L of the failed
// position included.
func TestRefusedDealsFromTheStoreAreInNoPnLFigure(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	p.Status, p.ErrorMessage = domain.PositionStatusFailed, "open not sent: kill switch"
	notSent := dealEventFor(p, domain.EventNotSent)
	notSent.Payload = json.RawMessage(`{"what":"open","rule":"order_guard","detail":"kill switch"}`)
	if err := ps.UpdatePosition(ctx, p, notSent, dealEventFor(p, domain.EventFailed)); err != nil {
		t.Fatal(err)
	}
	if err := ps.SavePositionPnL(ctx, p.UserID, &domain.PositionPnL{
		PositionID: p.ID, Status: domain.PositionStatusFailed, Currency: "USDT", Complete: true,
		Net: decimal.Zero, ComputedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if !keepRefused(t, ps, p.UserID, time.Now().UTC(), "api", 5) {
		t.Fatal("not kept")
	}

	records, err := ps.ReadDeals(ctx, p.UserID, domain.DealFilter{EventKinds: dealtrace.EventKinds})
	if err != nil || len(records) != 2 {
		t.Fatalf("%d deals, %v", len(records), err)
	}
	report := dealreport.Build(records, dealreport.Options{By: domain.DealsByCloseReason})

	total := report.Total
	if total.Deals != 2 || total.Closed != 0 || total.Complete != 0 || len(total.Money) != 0 {
		t.Errorf("total %+v", total)
	}
	if want := []domain.DealReportCount{{Reason: domain.DealEndRefused, Deals: 2}}; !slices.Equal(total.CloseReasons, want) {
		t.Errorf("close reasons %+v", total.CloseReasons)
	}
	details := []string{}
	for _, l := range report.LeftOut {
		if l.Reason != domain.NoEdgeRefused {
			t.Errorf("left out %+v", l)
		}
		details = append(details, l.Detail)
	}
	slices.Sort(details)
	if !slices.Equal(details, []string{"gone", "kill switch"}) {
		t.Errorf("details %v", details)
	}
}
