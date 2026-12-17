package postgres_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #221.

// forced records that the venue forced a leg's contracts off by one order.
func forced(t *testing.T, ps *pgstore.Store, p *domain.Position, leg, orderID string, whole bool) bool {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Microsecond)
	event := dealevent.New(p, domain.EventLiquidation, domain.Actor{Kind: domain.ActorPositionManager},
		domain.LiquidationEvent{
			Leg: leg, Venue: "bybit", Kind: domain.ForcedLiquidation, At: at, VenueOrderID: orderID,
			Contracts: decimal.RequireFromString("1"), BaseQty: decimal.RequireFromString("1"),
		})
	changed, err := ps.RecordLiquidation(context.Background(), p.UserID, p.ID,
		[]domain.LegLiquidation{{Leg: leg, Kind: domain.ForcedLiquidation, At: at, Whole: whole}}, event)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func positionNow(t *testing.T, ps *pgstore.Store, p *domain.Position) *domain.Position {
	t.Helper()
	got, err := ps.GetPosition(context.Background(), p.UserID, p.ID)
	if err != nil || got == nil {
		t.Fatalf("read position: %v, %v", got, err)
	}
	return got
}

// closeAs closes p as a writer that read it before anything was known of a
// liquidation does, with the event of the close.
func closeAs(t *testing.T, ps *pgstore.Store, p *domain.Position, reason domain.CloseReason) {
	t.Helper()
	closedAt := time.Now().UTC().Truncate(time.Microsecond)
	p.Status, p.CloseReason, p.ClosedAt, p.Liquidations = domain.PositionStatusClosed, reason, &closedAt, nil
	closed := dealevent.New(p, domain.EventClosed, domain.Actor{Kind: domain.ActorReactor},
		domain.ClosedEvent{CloseReason: reason})
	if err := ps.UpdatePosition(context.Background(), p, closed); err != nil {
		t.Fatal(err)
	}
}

func closedReasonOfEvent(t *testing.T, ps *pgstore.Store, p *domain.Position) domain.CloseReason {
	t.Helper()
	for _, e := range eventsOf(t, ps, p.UserID, p.DealID) {
		if e.Kind == domain.EventClosed {
			var closed domain.ClosedEvent
			if err := json.Unmarshal(e.Payload, &closed); err != nil {
				t.Fatal(err)
			}
			return closed.CloseReason
		}
	}
	t.Fatal("no closed event")
	return ""
}

func TestALiquidationBeforeTheCloseIsTheCloseReason(t *testing.T) {
	ps, p := ordersFixture(t)
	p.Status = domain.PositionStatusOpen
	if err := ps.UpdatePosition(context.Background(), p, dealEventFor(p, domain.EventOpened)); err != nil {
		t.Fatal(err)
	}
	if got := positionNow(t, ps, p); got.Liquidations != nil {
		t.Fatalf("a new position has %+v", got.Liquidations)
	}
	stale := *p

	if !forced(t, ps, p, "long", "liq-1", true) {
		t.Fatal("the first record changed nothing")
	}

	got := positionNow(t, ps, p)
	if got.CloseReason != "" || got.Status != domain.PositionStatusOpen || len(got.Liquidations) != 1 ||
		got.Liquidations[0].Leg != "long" || !got.Liquidations[0].Whole || got.Liquidations[0].At.IsZero() {
		t.Fatalf("open with a liquidated leg: %s %q %+v", got.Status, got.CloseReason, got.Liquidations)
	}
	// A writer holding an older copy drops nothing of it.
	if err := ps.UpdatePosition(context.Background(), &stale); err != nil {
		t.Fatal(err)
	}
	if got := positionNow(t, ps, p); len(got.Liquidations) != 1 {
		t.Fatalf("after a stale update: %+v", got.Liquidations)
	}

	closeAs(t, ps, &stale, domain.CloseReasonAutoClose)

	got = positionNow(t, ps, p)
	d := dealOf(t, ps, p.UserID, p.DealID)
	if got.CloseReason != domain.CloseReasonLiquidated || d.EndReason != string(domain.CloseReasonLiquidated) ||
		d.State != domain.DealStateClosed {
		t.Errorf("position %q, deal %s for %q", got.CloseReason, d.State, d.EndReason)
	}
	if reason := closedReasonOfEvent(t, ps, p); reason != domain.CloseReasonLiquidated {
		t.Errorf("the close event says %q", reason)
	}
}

func TestALiquidationLearntOfAfterTheCloseChangesTheReason(t *testing.T) {
	ps, p := ordersFixture(t)
	closeAs(t, ps, p, domain.CloseReasonAutoClose)
	if reason := closedReasonOfEvent(t, ps, p); reason != domain.CloseReasonAutoClose {
		t.Fatalf("the close event says %q", reason)
	}

	forced(t, ps, p, "short", "liq-1", true)

	got := positionNow(t, ps, p)
	d := dealOf(t, ps, p.UserID, p.DealID)
	if got.CloseReason != domain.CloseReasonLiquidated || d.EndReason != string(domain.CloseReasonLiquidated) {
		t.Errorf("position %q, deal for %q", got.CloseReason, d.EndReason)
	}
	// The timeline is added to, not rewritten.
	if reason := closedReasonOfEvent(t, ps, p); reason != domain.CloseReasonAutoClose {
		t.Errorf("the close event says %q", reason)
	}
}

func TestAVenueOrderIsOnTheTimelineOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	closeAs(t, ps, p, domain.CloseReasonNormal)

	// Part of the leg: an event, and the reason stays.
	forced(t, ps, p, "long", "liq-1", false)
	if got := positionNow(t, ps, p); got.CloseReason != domain.CloseReasonNormal || len(got.Liquidations) != 1 ||
		got.Liquidations[0].Whole {
		t.Fatalf("after part of a leg: %q %+v", got.CloseReason, got.Liquidations)
	}
	forced(t, ps, p, "long", "liq-1", false)
	forced(t, ps, p, "long", "liq-2", true)
	forced(t, ps, p, "short", "liq-1", false)

	got := positionNow(t, ps, p)
	if got.CloseReason != domain.CloseReasonLiquidated || len(got.Liquidations) != 2 || !got.Liquidations[0].Whole {
		t.Errorf("%q %+v", got.CloseReason, got.Liquidations)
	}
	want := []domain.DealEventKind{domain.EventCreated, domain.EventClosed,
		domain.EventLiquidation, domain.EventLiquidation, domain.EventLiquidation}
	if kinds := dealKinds(t, ps, dealOf(t, ps, p.UserID, p.DealID)); !slices.Equal(kinds, want) {
		t.Errorf("events %v, want %v", kinds, want)
	}
}

func TestRecordingWhatIsKnownChangesNothing(t *testing.T) {
	ps, p := ordersFixture(t)
	at := time.Now().UTC().Truncate(time.Microsecond)
	legs := []domain.LegLiquidation{{Leg: "long", Kind: domain.ForcedADL, At: at}}
	record := func(userID string) bool {
		t.Helper()
		changed, err := ps.RecordLiquidation(context.Background(), userID, p.ID, legs)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}

	if record("00000000-0000-4000-8000-000000000001") {
		t.Error("another user wrote to the position")
	}
	if !record(p.UserID) || record(p.UserID) {
		t.Error("want the first to change something, and the second nothing")
	}
}
