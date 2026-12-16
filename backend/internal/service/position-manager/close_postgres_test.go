package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// postgresPosition stores a position of 0.1 a leg, as heldPosition with the
// given status, for a new user on two venues. Needs PostgreSQL
// (GEMBO_TEST_DATABASE_URL).
func postgresPosition(t *testing.T, status domain.PositionStatus, edit func(*domain.Position)) (*pgstore.Store, *domain.Position) {
	t.Helper()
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
	user := &domain.User{Email: "close@example.test", PasswordHash: "unused"}
	must(ps.CreateUser(ctx, user))
	credential := func(venue string) string {
		t.Helper()
		c := &domain.ExchangeCredential{
			UserID: user.ID, ExchangeID: venue, Title: venue,
			APIKey: "test-key", APISecret: "test-secret",
		}
		must(ps.CreateExchangeCredential(ctx, c))
		return c.ID
	}
	p := heldPosition(status)
	p.ID, p.UserID = "", user.ID
	p.SizeType, p.RequestedSize = domain.SizeTypeQuantity, dec("0.1")
	p.ArbitrageType, p.Snapshot = domain.ArbitrageTypeFunding, json.RawMessage(`{}`)
	p.LongCredentialID, p.ShortCredentialID = credential("bybit"), credential("okx")
	if edit != nil {
		edit(p)
	}
	key := domain.OpportunityKey(p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	actor := domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID}
	must(ps.CreatePositionWithDeal(ctx, &domain.Deal{
		OpportunityKey: key, Strategy: p.ArbitrageType, Origin: domain.DealOriginOperator, CreatedBy: actor,
		OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: key, Absent: domain.OfferGone},
	}, p, domain.DealEvent{Kind: domain.EventCreated, At: time.Now().UTC(), Actor: actor, V: domain.DealEventVersion}))
	must(ps.UpdatePosition(ctx, p)) // the fills
	return ps, p
}

func storedPosition(t *testing.T, ps *pgstore.Store, p *domain.Position) *domain.Position {
	t.Helper()
	got, err := ps.GetPosition(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A retried close reads which legs have filled from the order records, so this
// one runs on the real store.
func TestARetriedCloseOnPostgresSendsOnlyTheLegStillHeld(t *testing.T) {
	ctx := context.Background()
	ps, p := postgresPosition(t, domain.PositionStatusClosing, nil)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	v := newVenues()
	okx := &flakyVenue{mockTradingExchange: v.okx, err: errVenueNo}
	tr := newTestTrader(ps, v.bybit, okx)
	stored := func() *domain.Position { return storedPosition(t, ps, p) }
	if err := tr.executeClose(ctx, p.UserID, p.ID); !errors.Is(err, errVenueNo) {
		t.Fatalf("error %v, want the venue's", err)
	}
	wantHeld(t, stored(), domain.PositionStatusPartiallyOpen, "0", "0.1")

	okx.err = nil
	again := stored()
	again.Status = domain.PositionStatusClosing
	must(ps.UpdatePosition(ctx, again))
	must(tr.executeClose(ctx, p.UserID, p.ID))

	if got := stored(); got.Status != domain.PositionStatusClosed || got.ErrorMessage != "" {
		t.Errorf("status %s, message %q; want closed and none", got.Status, got.ErrorMessage)
	}
	if n, m := len(v.bybit.createdOrders), len(v.okx.createdOrders); n != 1 || m != 1 {
		t.Errorf("bybit received %d orders and okx %d, want one each", n, m)
	}
	orders, err := ps.ListOrdersByPosition(ctx, p.UserID, p.ID)
	must(err)
	statuses := map[string]int{}
	for _, o := range orders {
		statuses[o.Leg+" "+o.Status]++
	}
	if len(orders) != 3 || statuses["long closed"] != 1 || statuses["short failed"] != 1 || statuses["short closed"] != 1 {
		t.Errorf("order records %v", statuses)
	}
}

// An open that is not undone is written to the real store, held, and closed
// from there.
func TestAnOpenNotUndoneOnPostgresIsHeldAndCanBeClosed(t *testing.T) {
	ctx := context.Background()
	ps, p := postgresPosition(t, domain.PositionStatusPending, func(p *domain.Position) {
		p.RequestedSize = dec("0.01")
		emptyOut(p, "long")
		emptyOut(p, "short")
		p.RequestedBaseQty = dec("0")
		p.LongEntryPrice, p.ShortEntryPrice = dec("0"), dec("0")
	})
	long, short := faultyVenues()
	short.createFrom, long.closeErr = 1, errVenueNo
	tr := newTestTrader(ps, long, short)

	if err := tr.executeOpen(ctx, p.UserID, p.ID); !errors.Is(err, errVenueNo) {
		t.Fatalf("error %v, want the venue's", err)
	}
	got := storedPosition(t, ps, p)
	wantNotUndone(t, got, domain.PositionStatusPartiallyOpen, "0.01", "0")

	long.closeErr = nil
	got.Status = domain.PositionStatusClosing
	if err := ps.UpdatePosition(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := tr.executeClose(ctx, p.UserID, p.ID); err != nil {
		t.Fatal(err)
	}
	if got := storedPosition(t, ps, p); got.Status != domain.PositionStatusClosed || got.ErrorMessage != "" {
		t.Errorf("status %s, message %q; want closed and none", got.Status, got.ErrorMessage)
	}
	if len(short.createdOrders) != 0 {
		t.Errorf("okx received %v", short.createdOrders)
	}
}
