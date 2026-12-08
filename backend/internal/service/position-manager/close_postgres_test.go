package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// A retried close reads which legs have filled from the order records, so this
// one runs on the real store. Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestARetriedCloseOnPostgresSendsOnlyTheLegStillHeld(t *testing.T) {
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
	p := heldPosition(domain.PositionStatusClosing)
	p.ID, p.UserID = "", user.ID
	p.SizeType, p.RequestedSize = domain.SizeTypeQuantity, dec("0.1")
	p.ArbitrageType, p.Snapshot = domain.ArbitrageTypeFunding, json.RawMessage(`{}`)
	p.LongCredentialID, p.ShortCredentialID = credential("bybit"), credential("okx")
	must(ps.CreatePosition(ctx, p))
	must(ps.UpdatePosition(ctx, p)) // the fills

	v := newVenues()
	okx := &flakyVenue{mockTradingExchange: v.okx, err: errVenueNo}
	tr := newTestTrader(ps, v.bybit, okx)
	stored := func() *domain.Position {
		t.Helper()
		got, err := ps.GetPosition(ctx, user.ID, p.ID)
		must(err)
		return got
	}

	if err := tr.executeClose(ctx, user.ID, p.ID); !errors.Is(err, errVenueNo) {
		t.Fatalf("error %v, want the venue's", err)
	}
	wantHeld(t, stored(), domain.PositionStatusPartiallyOpen, "0", "0.1")

	okx.err = nil
	again := stored()
	again.Status = domain.PositionStatusClosing
	must(ps.UpdatePosition(ctx, again))
	must(tr.executeClose(ctx, user.ID, p.ID))

	if got := stored(); got.Status != domain.PositionStatusClosed || got.ErrorMessage != "" {
		t.Errorf("status %s, message %q; want closed and none", got.Status, got.ErrorMessage)
	}
	if n, m := len(v.bybit.createdOrders), len(v.okx.createdOrders); n != 1 || m != 1 {
		t.Errorf("bybit received %d orders and okx %d, want one each", n, m)
	}
	orders, err := ps.ListOrdersByPosition(ctx, user.ID, p.ID)
	must(err)
	statuses := map[string]int{}
	for _, o := range orders {
		statuses[o.Leg+" "+o.Status]++
	}
	if len(orders) != 3 || statuses["long closed"] != 1 || statuses["short failed"] != 1 || statuses["short closed"] != 1 {
		t.Errorf("order records %v", statuses)
	}
}
