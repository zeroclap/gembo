package postgres_test

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #362.

func TestAPositionKeepsWhenALegLastGrew(t *testing.T) {
	ps, p := ordersFixture(t)
	if got := positionNow(t, ps, p); got.LastFillAt != nil {
		t.Fatalf("a new position has a last fill at %v", got.LastFillAt)
	}
	write := func(long, short string, events ...domain.DealEvent) *domain.Position {
		t.Helper()
		p.LongFilledQty = decimal.RequireFromString(long)
		p.ShortFilledQty = decimal.RequireFromString(short)
		if err := ps.UpdatePosition(context.Background(), p, events...); err != nil {
			t.Fatal(err)
		}
		return positionNow(t, ps, p)
	}
	p.Status = domain.PositionStatusOpen

	first := write("0.1", "0.1").LastFillAt
	if first == nil {
		t.Fatal("the write that filled the legs stamped nothing")
	}
	// Nothing grew: the same, a figure of it alone, and a leg that shrank.
	for _, q := range [][2]string{{"0.1", "0.1"}, {"0.05", "0.1"}} {
		if got := write(q[0], q[1]).LastFillAt; got == nil || !got.Equal(*first) {
			t.Fatalf("a write of %v moved the last fill from %v to %v", q, first, got)
		}
	}
	// Either leg, with and without events of the deal.
	second := write("0.05", "0.2").LastFillAt
	if second == nil || !second.After(*first) {
		t.Fatalf("the short leg grew: last fill %v, was %v", second, first)
	}
	third := write("0.2", "0.2", dealEventFor(p, domain.EventOpened)).LastFillAt
	if third == nil || !third.After(*second) {
		t.Fatalf("the long leg grew: last fill %v, was %v", third, second)
	}
}

func TestFillsAreAppliedToAPositionOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	order := domain.ExchangeOrder{
		UserID: p.UserID, PositionID: p.ID, ExchangeID: "bybit", Symbol: p.Symbol, Side: domain.OrderSideBuy,
		Leg: "long", Action: "open", Status: "closed", Unapplied: true,
	}
	if err := ps.CreateOrder(ctx, &order); err != nil {
		t.Fatal(err)
	}
	left := func() int {
		t.Helper()
		orders, err := ps.ListUnappliedOrders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(orders)
	}
	if n := left(); n != 1 {
		t.Fatalf("%d unapplied orders, want 1", n)
	}
	// Updating the order's record leaves the flag.
	order.FilledQty = decimal.RequireFromString("0.1")
	if err := ps.UpdateOrder(ctx, &order); err != nil {
		t.Fatal(err)
	}
	if n := left(); n != 1 {
		t.Fatalf("%d unapplied orders after an update, want 1", n)
	}

	// Another user's orders are not touched.
	if err := ps.ApplyFills(ctx, "00000000-0000-0000-0000-000000000000", nil, []string{order.ID}); err != nil {
		t.Fatal(err)
	}
	if n := left(); n != 1 {
		t.Fatalf("%d unapplied orders after another user's apply, want 1", n)
	}

	p.Status, p.LongFilledQty = domain.PositionStatusOpen, order.FilledQty
	if err := ps.ApplyFills(ctx, p.UserID, p, []string{order.ID}, dealEventFor(p, domain.EventOpened)); err != nil {
		t.Fatal(err)
	}
	if got := positionNow(t, ps, p); !got.LongFilledQty.Equal(order.FilledQty) || got.LastFillAt == nil {
		t.Errorf("position = %s filled at %v", got.LongFilledQty, got.LastFillAt)
	}
	if n := left(); n != 0 {
		t.Errorf("%d unapplied orders, want none", n)
	}

	// A write that fails applies nothing.
	bad := domain.ExchangeOrder{
		UserID: p.UserID, PositionID: p.ID, ExchangeID: "bybit", Symbol: p.Symbol, Side: domain.OrderSideBuy,
		Leg: "long", Action: "open", Status: "closed", Unapplied: true,
	}
	if err := ps.CreateOrder(ctx, &bad); err != nil {
		t.Fatal(err)
	}
	broken := *p
	broken.ErrorMessage = "a NUL byte \x00, which Postgres takes in no text"
	if err := ps.ApplyFills(ctx, p.UserID, &broken, []string{bad.ID}); err == nil {
		t.Fatal("a position that cannot be written was written")
	}
	if n := left(); n != 1 {
		t.Errorf("%d unapplied orders after a failed write, want 1", n)
	}
}
