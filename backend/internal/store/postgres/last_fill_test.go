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
