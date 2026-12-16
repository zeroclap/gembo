package postgres_test

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #214:
// migration 021 and the cancel of a deal that has not entered.

func TestOnlyADealThatHasNotEnteredIsCancelled(t *testing.T) {
	ctx := context.Background()
	ps, p, db := ordersFixtureAt(t)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// deal stores a deal of the fixture's user with no position.
	deal := func(state domain.DealState) string {
		t.Helper()
		var id string
		err := conn.QueryRow(ctx, `
			INSERT INTO deals (user_id, opportunity_key, strategy, origin, state, offer_at_create, request, created_by, expires_at)
			SELECT user_id, opportunity_key, strategy, origin, $2, offer_at_create, request, created_by,
				NOW() + INTERVAL '1 hour' -- an armed deal cannot be without one
			FROM deals WHERE id = $1 RETURNING id`, p.DealID, state).Scan(&id)
		if err != nil {
			t.Fatalf("a %s deal: %v", state, err)
		}
		return id
	}
	// at is as the database keeps a time.
	at := time.Now().UTC().Truncate(time.Microsecond)
	cancel := func(userID, id string) bool {
		t.Helper()
		done, err := ps.CancelDeal(ctx, userID, id, domain.DealEvent{
			UserID: userID, DealID: id, At: at, Kind: domain.EventCancelled, V: domain.DealEventVersion,
			Actor:   domain.Actor{Kind: domain.ActorOperator, UserID: userID},
			Payload: json.RawMessage(`{"reason":"before_entry"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		return done
	}

	for _, state := range []domain.DealState{domain.DealStateProposed, domain.DealStateArmed} {
		id := deal(state)
		if cancel("00000000-0000-4000-8000-000000000001", id) {
			t.Errorf("another user cancelled a %s deal", state)
		}
		if !cancel(p.UserID, id) {
			t.Fatalf("a %s deal was not cancelled", state)
		}
		d := dealOf(t, ps, p.UserID, id)
		if d.State != domain.DealStateCancelled || d.EndReason != "cancelled" || d.EndedAt == nil || !d.EndedAt.Equal(at) {
			t.Errorf("the %s deal became %+v", state, d)
		}
		events := eventsOf(t, ps, p.UserID, id)
		if len(events) != 1 || events[0].Kind != domain.EventCancelled || events[0].DealID != id ||
			events[0].PositionID != "" || events[0].Actor.Kind != domain.ActorOperator || !events[0].At.Equal(at) {
			t.Errorf("events of the %s deal: %+v", state, events)
		}
		// A second cancel changes and adds nothing.
		if cancel(p.UserID, id) || len(eventsOf(t, ps, p.UserID, id)) != 1 {
			t.Errorf("the %s deal was cancelled twice", state)
		}
	}

	// One that has a position, or has ended, is left as it is.
	if cancel(p.UserID, p.DealID) {
		t.Error("a deal that is entering was cancelled")
	}
	if d := dealOf(t, ps, p.UserID, p.DealID); d.State != domain.DealStateEntering || d.EndedAt != nil {
		t.Errorf("the entering deal became %+v", d)
	}
	if kinds := dealKinds(t, ps, dealOf(t, ps, p.UserID, p.DealID)); !slices.Equal(kinds, []domain.DealEventKind{domain.EventCreated}) {
		t.Errorf("events of the entering deal: %v", kinds)
	}
	if cancel(p.UserID, deal(domain.DealStateExpired)) {
		t.Error("an expired deal was cancelled")
	}
	if _, err := conn.Exec(ctx, `UPDATE deals SET state = 'waiting' WHERE id = $1`, p.DealID); err == nil {
		t.Error("a state that is none was stored")
	}
}

// Down, migration 021 ends the deals of the states it removes; up again it
// allows them.
func TestTheEntryStatesMigration(t *testing.T) {
	ctx := context.Background()
	ps, p, db := ordersFixtureAt(t)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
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
	setState := func(state domain.DealState) error {
		_, err := conn.Exec(ctx, `UPDATE deals SET state = $2, expires_at = NOW() + INTERVAL '1 hour' WHERE id = $1`,
			p.DealID, state)
		return err
	}

	if err := setState(domain.DealStateArmed); err != nil {
		t.Fatal(err)
	}
	migrate("021_add_entry_deal_states.down.sql")
	if d := dealOf(t, ps, p.UserID, p.DealID); d.State != domain.DealStateCancelled || d.EndReason != "cancelled" || d.EndedAt == nil {
		t.Errorf("an armed deal became %+v", d)
	}
	for _, state := range []domain.DealState{domain.DealStateProposed, domain.DealStateArmed, domain.DealStateExpired} {
		if err := setState(state); err == nil {
			t.Errorf("%s is stored without migration 021", state)
		}
	}
	migrate("021_add_entry_deal_states.up.sql")
	for _, state := range []domain.DealState{domain.DealStateProposed, domain.DealStateArmed, domain.DealStateExpired} {
		if err := setState(state); err != nil {
			t.Errorf("%s: %v", state, err)
		}
	}
}
