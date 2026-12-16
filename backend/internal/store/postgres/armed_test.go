package postgres_test

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #216: the
// deals that wait to be entered.

// armedDeal is a deal of the trade of p, armed until expires, and whether it was
// stored under the cap most.
func armedDeal(t *testing.T, ps *pgstore.Store, p *domain.Position, expires time.Time, most int) (*domain.Deal, bool) {
	t.Helper()
	actor := domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID}
	key := domain.OpportunityKey(p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	d := &domain.Deal{
		UserID: p.UserID, OpportunityKey: key, Strategy: p.ArbitrageType, Origin: domain.DealOriginOperator, CreatedBy: actor,
		OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: key, Absent: domain.OfferGone},
		Request:       json.RawMessage(`{"symbol":"` + p.Symbol + `"}`),
		ExpiresAt:     &expires,
	}
	stored, err := ps.CreateArmedDeal(context.Background(), d, domain.DealEvent{
		Kind: domain.EventArmed, At: time.Now().UTC(), Actor: actor, V: domain.DealEventVersion,
		Payload: json.RawMessage(`{"expires_at":"2026-01-01T00:00:00Z"}`),
	}, most)
	if err != nil {
		t.Fatal(err)
	}
	return d, stored
}

// entry is what position-manager stores when it enters d, at at.
func entry(p *domain.Position, d *domain.Deal, at time.Time) (*domain.Position, domain.DealEvent) {
	next := *p
	next.ID, next.DealID, next.Status = "", "", domain.PositionStatusPending
	d.OfferAtCreate.Absent, d.OfferAtCreate.Version = "", "v1:acted"
	return &next, domain.DealEvent{
		DealID: d.ID, UserID: d.UserID, At: at, Kind: domain.EventTriggered, V: domain.DealEventVersion,
		Actor: domain.Actor{Kind: domain.ActorStrategy, Path: "armed_entry"}, Payload: json.RawMessage(`{}`),
	}
}

func TestAnArmedDealIsStoredUnderTheCap(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)

	d, stored := armedDeal(t, ps, p, expires, 2)
	if !stored || d.ID == "" || d.State != domain.DealStateArmed || d.CreatedAt.IsZero() {
		t.Fatalf("stored %v, %+v", stored, d)
	}
	got := dealOf(t, ps, p.UserID, d.ID)
	if got.State != domain.DealStateArmed || got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) || got.PositionID != "" {
		t.Errorf("read back %+v", got)
	}
	events := eventsOf(t, ps, p.UserID, d.ID)
	if len(events) != 1 || events[0].Kind != domain.EventArmed || events[0].PositionID != "" {
		t.Errorf("events %+v", events)
	}

	// Two at once do not both pass a cap with room for one.
	var wg sync.WaitGroup
	results := make([]bool, 4)
	for i := range results {
		wg.Go(func() { _, results[i] = armedDeal(t, ps, p, expires, 2) })
	}
	wg.Wait()
	if n := count(results); n != 1 {
		t.Errorf("%d of 4 stored past one armed deal under a cap of 2, want 1", n)
	}
	list, err := ps.ListArmedDeals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Errorf("%d armed deals listed, want 2", len(list))
	}
	// One whose time ran out and that nothing has ended yet leaves its room.
	if _, stored := armedDeal(t, ps, p, time.Now().Add(-time.Minute), 3); !stored {
		t.Fatal("not stored under the cap")
	}
	if _, stored := armedDeal(t, ps, p, expires, 3); !stored {
		t.Error("an expired deal counts against the cap")
	}
}

func count(v []bool) (n int) {
	for _, ok := range v {
		if ok {
			n++
		}
	}
	return n
}

// A deal enters at most once, however many try at once, and a cancel and an
// entry cannot both happen.
func TestAnArmedDealEntersAtMostOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, _ := armedDeal(t, ps, p, time.Now().UTC().Add(time.Hour), 10)

	var wg sync.WaitGroup
	entered := make([]bool, 4)
	positions := make([]*domain.Position, 4)
	for i := range entered {
		wg.Go(func() {
			claim := *d
			pos, triggered := entry(p, &claim, time.Now().UTC())
			ok, err := ps.EnterArmedDeal(ctx, &claim, pos, triggered)
			if err != nil {
				t.Error(err)
			}
			entered[i], positions[i] = ok, pos
		})
	}
	wg.Wait()
	if n := count(entered); n != 1 {
		t.Fatalf("%d entries of one deal, want 1", n)
	}
	got := dealOf(t, ps, p.UserID, d.ID)
	winner := positions[slices.Index(entered, true)]
	if got.State != domain.DealStateEntering || got.PositionID != winner.ID || got.OfferAtCreate.Version != "v1:acted" {
		t.Errorf("deal %+v, position %s", got, winner.ID)
	}
	events := eventsOf(t, ps, p.UserID, d.ID)
	if kinds := []domain.DealEventKind{events[0].Kind, events[len(events)-1].Kind}; len(events) != 2 ||
		!slices.Equal(kinds, []domain.DealEventKind{domain.EventArmed, domain.EventTriggered}) || events[1].PositionID != winner.ID {
		t.Errorf("events %+v", events)
	}
	// The position that was made is the one a pending armed position is listed as.
	unsent, err := ps.ListUnsentArmedPositions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(unsent) != 1 || unsent[0].ID != winner.ID {
		t.Errorf("unsent %+v", unsent)
	}
	// A cancel after it entered changes nothing.
	done, err := ps.CancelDeal(ctx, p.UserID, d.ID, domain.DealEvent{
		Kind: domain.EventCancelled, At: time.Now().UTC(), Actor: domain.Actor{Kind: domain.ActorOperator}, V: 1,
	})
	if err != nil || done {
		t.Errorf("cancelled an entered deal: %v %v", done, err)
	}
	// An operator's pending position is not one of an armed deal.
	mine := *p
	mine.ID, mine.Status = "", domain.PositionStatusPending
	if err := createPosition(ctx, ps, &mine); err != nil {
		t.Fatal(err)
	}
	if unsent, _ = ps.ListUnsentArmedPositions(ctx); len(unsent) != 1 {
		t.Errorf("an operator's pending position is listed: %+v", unsent)
	}
}

func TestACancelledOrExpiredArmedDealDoesNotEnter(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	actor := domain.Actor{Kind: domain.ActorStrategy}
	expiredAt := func(d *domain.Deal, at time.Time) bool {
		t.Helper()
		done, err := ps.ExpireDeal(ctx, p.UserID, d.ID, domain.DealEvent{
			Kind: domain.EventExpired, At: at, Actor: actor, V: 1, Payload: json.RawMessage(`{}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		return done
	}
	enter := func(d *domain.Deal, at time.Time) bool {
		t.Helper()
		claim := *d
		pos, triggered := entry(p, &claim, at)
		ok, err := ps.EnterArmedDeal(ctx, &claim, pos, triggered)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	cancelled, _ := armedDeal(t, ps, p, now.Add(time.Hour), 10)
	if done, err := ps.CancelDeal(ctx, p.UserID, cancelled.ID, domain.DealEvent{
		Kind: domain.EventCancelled, At: now, Actor: domain.Actor{Kind: domain.ActorOperator}, V: 1,
	}); err != nil || !done {
		t.Fatalf("cancel: %v %v", done, err)
	}
	if enter(cancelled, now) || expiredAt(cancelled, now.Add(2*time.Hour)) {
		t.Error("a cancelled deal entered or expired")
	}

	d, _ := armedDeal(t, ps, p, now.Add(time.Hour), 10)
	if expiredAt(d, now.Add(time.Minute)) {
		t.Error("expired before its time")
	}
	if enter(d, now.Add(time.Hour)) {
		t.Error("entered at its expiry")
	}
	if !expiredAt(d, now.Add(time.Hour)) {
		t.Fatal("not expired at its time")
	}
	got := dealOf(t, ps, p.UserID, d.ID)
	if got.State != domain.DealStateExpired || got.EndReason != "expired" || got.EndedAt == nil || got.PositionID != "" {
		t.Errorf("expired deal %+v", got)
	}
	if expiredAt(d, now.Add(2*time.Hour)) || enter(d, now) {
		t.Error("an expired deal expired again or entered")
	}
}

func TestEventsOfADealWithoutAPosition(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, _ := armedDeal(t, ps, p, time.Now().UTC().Add(time.Hour), 10)
	event := domain.DealEvent{
		DealID: d.ID, UserID: p.UserID, At: time.Now().UTC(), Kind: domain.EventNotSent, V: 1,
		Actor: domain.Actor{Kind: domain.ActorStrategy}, Payload: json.RawMessage(`{"what":"open","rule":"order_guard","detail":"x"}`),
	}
	other := event
	other.UserID = "00000000-0000-4000-8000-000000000001"
	if err := ps.AppendEventsOfDeals(ctx, event, other); err != nil {
		t.Fatal(err)
	}
	events := eventsOf(t, ps, p.UserID, d.ID)
	if len(events) != 2 || events[1].Kind != domain.EventNotSent || events[1].PositionID != "" {
		t.Errorf("events %+v, want the armed one and one not_sent, none of another user", events)
	}
}

// Down, migration 023 ends the armed deals, which nothing would evaluate; up
// again it needs a time of an armed one.
func TestTheArmedEntryMigration(t *testing.T) {
	ctx := context.Background()
	ps, p, db := ordersFixtureAt(t)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	d, _ := armedDeal(t, ps, p, time.Now().UTC().Add(time.Hour), 10)
	migrate := func(file string) {
		t.Helper()
		sql, err := os.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}

	migrate("023_add_armed_entry.down.sql")
	var state, reason string
	if err := conn.QueryRow(ctx, `SELECT state, end_reason FROM deals WHERE id = $1`, d.ID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" || reason != "cancelled" {
		t.Errorf("an armed deal became %s (%s)", state, reason)
	}
	migrate("023_add_armed_entry.up.sql")
	if _, err := conn.Exec(ctx, `UPDATE deals SET state = 'armed' WHERE id = $1`, d.ID); err == nil {
		t.Error("an armed deal with no expiry was stored")
	}
}
