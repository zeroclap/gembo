package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #210.

func dealEventFor(p *domain.Position, kind domain.DealEventKind) domain.DealEvent {
	return domain.DealEvent{
		UserID: p.UserID, PositionID: p.ID, At: time.Now().UTC(), Kind: kind,
		Actor: domain.Actor{Kind: domain.ActorPositionManager, Path: "operator"}, V: domain.DealEventVersion,
		Payload: json.RawMessage(`{"n":1}`),
	}
}

func dealOf(t *testing.T, ps *pgstore.Store, userID, id string) *domain.Deal {
	t.Helper()
	rec, err := ps.ReadDeal(context.Background(), userID, id)
	if err != nil || rec == nil {
		t.Fatalf("read deal %s: %v, %v", id, rec, err)
	}
	return &rec.Deal
}

func eventsOf(t *testing.T, ps *pgstore.Store, userID, dealID string) []domain.DealEvent {
	t.Helper()
	rec, err := ps.ReadDeal(context.Background(), userID, dealID)
	if err != nil || rec == nil {
		t.Fatalf("read deal %s: %v, %v", dealID, rec, err)
	}
	return rec.Events
}

func dealKinds(t *testing.T, ps *pgstore.Store, d *domain.Deal) []domain.DealEventKind {
	t.Helper()
	events := eventsOf(t, ps, d.UserID, d.ID)
	kinds := make([]domain.DealEventKind, len(events))
	for i, e := range events {
		kinds[i] = e.Kind
	}
	return kinds
}

func TestAPositionUpdateWritesItsEventsAndTheDealsState(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	other := "00000000-0000-4000-8000-000000000001"

	d := dealOf(t, ps, p.UserID, p.DealID)
	if d.State != domain.DealStateEntering || d.PositionID != p.ID || d.Origin != domain.DealOriginOperator {
		t.Fatalf("new deal %+v", d)
	}
	if byPosition := dealOf(t, ps, p.UserID, p.ID); byPosition.ID != d.ID {
		t.Fatalf("by position: %+v", byPosition)
	}
	created := eventsOf(t, ps, p.UserID, d.ID)
	if len(created) != 1 || created[0].PositionID != p.ID {
		t.Fatalf("created events %+v", created)
	}
	var payload map[string]any
	if err := json.Unmarshal(created[0].Payload, &payload); err != nil || payload["position_id"] != p.ID {
		t.Fatalf("created payload %s, %v", created[0].Payload, err)
	}

	step := func(status domain.PositionStatus, state domain.DealState, kinds ...domain.DealEventKind) {
		t.Helper()
		p.Status = status
		events := make([]domain.DealEvent, len(kinds))
		for i, k := range kinds {
			events[i] = dealEventFor(p, k)
		}
		if err := ps.UpdatePosition(ctx, p, events...); err != nil {
			t.Fatal(err)
		}
		got := dealOf(t, ps, p.UserID, p.DealID)
		if got.State != state {
			t.Errorf("after %s: deal %s, want %s", status, got.State, state)
		}
		position, err := ps.GetPosition(ctx, p.UserID, p.ID)
		if err != nil || position.Status != status || position.DealID != d.ID {
			t.Errorf("position %+v, %v", position, err)
		}
	}
	step(domain.PositionStatusOpening, domain.DealStateEntering, domain.EventOpening)
	step(domain.PositionStatusOpen, domain.DealStateHeld, domain.EventStep, domain.EventOpened)
	step(domain.PositionStatusClosing, domain.DealStateExiting, domain.EventCloseRequested)
	step(domain.PositionStatusOpen, domain.DealStateHeld, domain.EventCloseNotSent)
	// Without events the statement is the position's alone.
	p.Status = domain.PositionStatusOpen
	if err := ps.UpdatePosition(ctx, p); err != nil {
		t.Fatal(err)
	}
	closedAt := time.Now().UTC().Truncate(time.Microsecond)
	p.CloseReason, p.ClosedAt = domain.CloseReasonNormal, &closedAt
	step(domain.PositionStatusClosed, domain.DealStateClosed, domain.EventClosed)

	got := dealOf(t, ps, p.UserID, p.DealID)
	if got.EndedAt == nil || !got.EndedAt.Equal(closedAt) || got.EndReason != string(domain.CloseReasonNormal) {
		t.Errorf("ended %v for %q, want %v normal", got.EndedAt, got.EndReason, closedAt)
	}
	want := []domain.DealEventKind{domain.EventCreated, domain.EventOpening, domain.EventStep, domain.EventOpened,
		domain.EventCloseRequested, domain.EventCloseNotSent, domain.EventClosed}
	if kinds := dealKinds(t, ps, got); !slices.Equal(kinds, want) {
		t.Errorf("events %v, want %v", kinds, want)
	}

	// Another user reads nothing and writes nothing.
	if rec, err := ps.ReadDeal(ctx, other, p.DealID); err != nil || rec != nil {
		t.Errorf("another user's deal: %+v, %v", rec, err)
	}
	if records, err := ps.ReadDeals(ctx, other, domain.DealFilter{}); err != nil || len(records) != 0 {
		t.Errorf("another user's deals: %v, %v", records, err)
	}
	foreign := dealEventFor(p, domain.EventFeedHeld)
	foreign.UserID = other
	if err := ps.AppendDealEvents(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := ps.AppendDealEvents(ctx, dealEventFor(p, domain.EventFeedHeld), dealEventFor(p, domain.EventFeedReleased)); err != nil {
		t.Fatal(err)
	}
	want = append(want, domain.EventFeedHeld, domain.EventFeedReleased)
	if kinds := dealKinds(t, ps, got); !slices.Equal(kinds, want) {
		t.Errorf("events %v, want %v", kinds, want)
	}
}

func TestEventsWrittenTogetherKeepTheWritersOrder(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	first := dealEventFor(p, domain.EventNotSent)
	earlier := dealEventFor(p, domain.EventCloseNotSent)
	earlier.At = first.At.Add(-time.Second)

	if err := ps.UpdatePosition(ctx, p, first, earlier); err != nil {
		t.Fatal(err)
	}

	want := []domain.DealEventKind{domain.EventCreated, domain.EventNotSent, domain.EventCloseNotSent}
	if kinds := dealKinds(t, ps, dealOf(t, ps, p.UserID, p.DealID)); !slices.Equal(kinds, want) {
		t.Errorf("events %v, want %v", kinds, want)
	}
}

// The state and the event are one statement: an event the database refuses
// leaves the position and the deal as they were.
func TestAnEventThatIsRefusedLeavesThePositionUnchanged(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	noise := make([]byte, 8<<10)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	big := dealEventFor(p, domain.EventOpened)
	big.Payload = json.RawMessage(`{"noise":"` + hex.EncodeToString(noise) + `"}`)

	p.Status, p.ErrorMessage = domain.PositionStatusOpen, "written with a refused event"
	err := ps.UpdatePosition(ctx, p, dealEventFor(p, domain.EventStep), big)

	if err == nil {
		t.Fatal("expected the payload cap to refuse the write")
	}
	position, gerr := ps.GetPosition(ctx, p.UserID, p.ID)
	if gerr != nil || position.Status != domain.PositionStatusOpening || position.ErrorMessage != "" {
		t.Errorf("position %s %q, %v: want it unchanged", position.Status, position.ErrorMessage, gerr)
	}
	d := dealOf(t, ps, p.UserID, p.DealID)
	if d.State != domain.DealStateEntering {
		t.Errorf("deal %s, want entering", d.State)
	}
	if kinds := dealKinds(t, ps, d); !slices.Equal(kinds, []domain.DealEventKind{domain.EventCreated}) {
		t.Errorf("events %v, want only created", kinds)
	}
}

func TestADeletedPositionLeavesACancelledDeal(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)

	if err := ps.DeletePosition(ctx, p.UserID, p.ID, dealEventFor(p, domain.EventCancelled)); err != nil {
		t.Fatal(err)
	}

	d := dealOf(t, ps, p.UserID, p.DealID)
	if d.State != domain.DealStateCancelled || d.EndReason != "cancelled" || d.EndedAt == nil || d.PositionID != "" {
		t.Errorf("deal %+v", d)
	}
	events := eventsOf(t, ps, p.UserID, d.ID)
	if len(events) != 2 || events[1].Kind != domain.EventCancelled || events[0].PositionID != "" {
		t.Errorf("events %+v: want created and cancelled, kept with no position", events)
	}
}

// Everything the api puts on a deal comes back as it was stored.
func TestADealKeepsWhatWasAccepted(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	age := int64(250)
	d := &domain.Deal{
		OpportunityKey: "k", Strategy: domain.ArbitrageTypeFunding, Origin: domain.DealOriginOperator,
		OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: "k", Version: "v1:read",
			Arbitrage: &domain.Arbitrage{Type: domain.ArbitrageTypeFunding}, ReadAt: time.Now().UTC().Truncate(time.Second)},
		OfferShown: &domain.Offer{Schema: domain.OfferSchemaV1, Key: "k", Version: "v1:shown"},
		OfferDrift: &domain.OfferDrift{NetAPRDelta: decimal.NewNullDecimal(decimal.RequireFromString("-0.8")), ReadAgeMs: &age},
		Request:    json.RawMessage(`{"symbol":"BTC/USDT:USDT"}`),
		Bounds:     json.RawMessage(`{"min_net_apr":"12"}`),
		CreatedBy:  domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID, TokenID: "jti", Client: "gembo/test"},
	}
	next := *p
	if err := ps.CreatePositionWithDeal(ctx, d, &next, dealEventFor(p, domain.EventCreated)); err != nil {
		t.Fatal(err)
	}

	got := dealOf(t, ps, p.UserID, next.ID)

	offer, err := ps.PositionOffer(ctx, p.UserID, next.ID)
	if err != nil || offer == nil || offer.Version != "v1:read" || offer.Arbitrage == nil {
		t.Errorf("offer of the position = %+v, %v", offer, err)
	}
	if other, err := ps.PositionOffer(ctx, "00000000-0000-4000-8000-000000000001", next.ID); err != nil || other != nil {
		t.Errorf("another user's offer = %+v, %v", other, err)
	}

	if got.ID != d.ID || got.PositionID != next.ID || got.CreatedBy != d.CreatedBy || got.EndedAt != nil {
		t.Errorf("deal %+v", got)
	}
	if got.OfferAtCreate.Version != "v1:read" || got.OfferAtCreate.Arbitrage == nil ||
		!got.OfferAtCreate.ReadAt.Equal(d.OfferAtCreate.ReadAt) || got.OfferShown == nil ||
		got.OfferShown.Version != "v1:shown" || got.OfferDrift == nil ||
		!got.OfferDrift.NetAPRDelta.Decimal.Equal(d.OfferDrift.NetAPRDelta.Decimal) || *got.OfferDrift.ReadAgeMs != age {
		t.Errorf("offer %+v, shown %+v, drift %+v", got.OfferAtCreate, got.OfferShown, got.OfferDrift)
	}
	var request, bounds map[string]string
	if err := errors.Join(json.Unmarshal(got.Request, &request), json.Unmarshal(got.Bounds, &bounds)); err != nil ||
		request["symbol"] != "BTC/USDT:USDT" || bounds["min_net_apr"] != "12" {
		t.Errorf("request %s, bounds %s, %v", got.Request, got.Bounds, err)
	}
}

// Migration 019 gives every position a legacy deal from what its row holds, once.
// Migration 020 then drops the row's copy of the offer, and its down puts it back
// from the deal as it was.
func TestTheDealBackfill(t *testing.T) {
	ctx := context.Background()
	ps, p, db := ordersFixtureAt(t)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	migrate := func(file string) {
		t.Helper()
		sql, err := os.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql))
	}
	// The schema as it was before 019: the column of the offer, and no deals.
	migrate("036_rule_warnings.down.sql") // it refers to work orders
	migrate("035_work_orders.down.sql")   // it refers to deals
	migrate("020_drop_position_snapshot.down.sql")
	migrate("019_create_deals.down.sql")
	exec(`UPDATE positions SET snapshot = '{}' WHERE id = $1`, p.ID)

	// position copies the fixture's row with another status and snapshot.
	position := func(status, arbitrageType, snapshot, closeReason string) string {
		t.Helper()
		var id string
		err := conn.QueryRow(ctx, `
			INSERT INTO positions (user_id, symbol, status, size_type, requested_size, long_exchange_id,
				long_credential_id, short_exchange_id, short_credential_id, arbitrage_type, snapshot,
				close_reason, closed_at, total_funding_pnl)
			SELECT user_id, symbol, $2, size_type, requested_size, long_exchange_id, long_credential_id,
				short_exchange_id, short_credential_id, $3, $4::jsonb, NULLIF($5, ''),
				CASE WHEN $2 = 'closed' THEN NOW() END, 1.5
			FROM positions WHERE id = $1 RETURNING id`, p.ID, status, arbitrageType, snapshot, closeReason).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const funding = `{"type":"funding","symbol":"BTC/USDT:USDT","funding":{"long":{"exchange_id":"gate"}}}`
	const spread = `{"type":"spread","symbol":"BTC/USDT:USDT","spread":{"buy_exchange_id":"gate"}}`
	const typed = `{"schema":1,"key":"k","version":"v1:read","arbitrage":{"type":"funding"},` +
		`"offer_shown":{"schema":1,"key":"k","version":"v1:shown"},"offer_drift":{"net_apr_delta":"1"}}`
	blob := position("closed", "funding", funding, "normal")
	spreadID := position("open", "spread", spread, "")
	typedID := position("failed", "funding", typed, "")
	gone := position("closing", "funding", `{"absent":"gone"}`, "")

	migrate("019_create_deals.up.sql")
	// A second run finds every position dealt with and adds nothing.
	migrate("019_create_deals.up.sql")
	// The reads of today need the columns that later migrations add.
	migrate("023_add_armed_entry.up.sql")
	migrate("035_work_orders.up.sql")
	migrate("036_rule_warnings.up.sql")

	var deals, events, derived int
	if err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM deals), (SELECT count(*) FROM deal_events),
		(SELECT count(*) FROM deal_events WHERE derived)`).Scan(&deals, &events, &derived); err != nil {
		t.Fatal(err)
	}
	if deals != 5 || events != 6 || derived != 6 {
		t.Errorf("%d deals, %d events, %d derived; want 5, 6 (5 created and 1 closed), 6", deals, events, derived)
	}

	of := func(positionID string) *domain.Deal {
		t.Helper()
		d := dealOf(t, ps, p.UserID, positionID)
		if d.Origin != domain.DealOriginLegacy || d.CreatedBy.Kind != domain.ActorUnknown || string(d.Request) != "{}" {
			t.Errorf("deal of %s: %+v", positionID, d)
		}
		return d
	}
	empty := of(p.ID)
	if empty.State != domain.DealStateEntering || empty.OfferAtCreate.Absent != domain.OfferLegacyEmpty ||
		empty.OfferAtCreate.Schema != domain.OfferSchemaLegacy || empty.OpportunityKey != "funding|BTC/USDT:USDT|gate|okx" {
		t.Errorf("of {}: %+v", empty)
	}
	d := of(blob)
	var legacy map[string]any
	if err := json.Unmarshal(d.OfferAtCreate.Legacy, &legacy); err != nil || legacy["type"] != "funding" ||
		d.State != domain.DealStateClosed || d.EndReason != "normal" || d.EndedAt == nil || d.OfferShown != nil {
		t.Errorf("of a funding blob: %+v, %v", d, err)
	}
	if kinds := dealKinds(t, ps, d); !slices.Equal(kinds, []domain.DealEventKind{domain.EventCreated, domain.EventClosed}) {
		t.Errorf("events %v", kinds)
	}
	closedEvents := eventsOf(t, ps, p.UserID, d.ID)
	var closed domain.ClosedEvent
	if err := json.Unmarshal(closedEvents[1].Payload, &closed); err != nil || closed.CloseReason != domain.CloseReasonNormal ||
		!closed.TotalFundingPnL.Equal(decimal.RequireFromString("1.5")) {
		t.Errorf("closed %s, %v", closedEvents[1].Payload, err)
	}
	d = of(spreadID)
	if d.State != domain.DealStateHeld || d.Strategy != domain.ArbitrageTypeSpread || d.OfferAtCreate.Legacy == nil ||
		d.OpportunityKey != "spread|BTC/USDT:USDT|gate|okx" {
		t.Errorf("of a spread blob: %+v", d)
	}
	d = of(typedID)
	if d.State != domain.DealStateFailed || d.OfferAtCreate.Schema != domain.OfferSchemaV1 ||
		d.OfferAtCreate.Version != "v1:read" || d.OfferShown == nil || d.OfferShown.Version != "v1:shown" ||
		d.OfferDrift == nil || !d.OfferDrift.NetAPRDelta.Valid {
		t.Errorf("of a typed record: %+v", d)
	}
	d = of(gone)
	if d.State != domain.DealStateExiting || d.OfferAtCreate.Absent != domain.OfferGone {
		t.Errorf("of an absent record: %+v", d)
	}

	// What the P&L reads of a position is what its deal holds.
	offer, err := ps.PositionOffer(ctx, p.UserID, blob)
	if err != nil || offer == nil || offer.Schema != domain.OfferSchemaLegacy || !sameJSON(t, offer.Legacy, funding) {
		t.Errorf("offer of a funding blob = %+v, %v", offer, err)
	}

	migrate("020_drop_position_snapshot.up.sql")
	var columns int
	const columnSQL = `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'positions' AND column_name = 'snapshot'`
	if err := conn.QueryRow(ctx, columnSQL).Scan(&columns); err != nil || columns != 0 {
		t.Errorf("after 020 up: %d snapshot columns, %v", columns, err)
	}

	migrate("020_drop_position_snapshot.down.sql")
	for id, want := range map[string]string{
		p.ID: `{}`, blob: funding, spreadID: spread, typedID: typed, gone: `{"absent":"gone"}`,
	} {
		var got []byte
		if err := conn.QueryRow(ctx, `SELECT snapshot FROM positions WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if !sameJSON(t, got, want) {
			t.Errorf("after 020 down: snapshot %s, want %s", got, want)
		}
	}
}

// sameJSON reports whether two documents hold the same, whatever their order.
func sameJSON(t *testing.T, got []byte, want string) bool {
	t.Helper()
	var a, b any
	if err := errors.Join(json.Unmarshal(got, &a), json.Unmarshal([]byte(want), &b)); err != nil {
		t.Fatalf("compare %s with %s: %v", got, want, err)
	}
	return reflect.DeepEqual(a, b)
}
