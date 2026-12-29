package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #352.

func TestAPositionKeepsWhenItsMarginFiguresWereRead(t *testing.T) {
	ps, p := ordersFixture(t)
	if got := positionNow(t, ps, p); got.LongMarginReadAt != nil || got.ShortMarginReadAt != nil {
		t.Fatalf("a new position has read times %v and %v", got.LongMarginReadAt, got.ShortMarginReadAt)
	}

	at := time.Now().UTC().Truncate(time.Microsecond)
	p.Status, p.LongMarginReadAt = domain.PositionStatusOpen, &at
	// Both ways of writing: alone, and with events of the deal.
	if err := ps.UpdatePosition(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	got := positionNow(t, ps, p)
	if got.LongMarginReadAt == nil || !got.LongMarginReadAt.Equal(at) || got.ShortMarginReadAt != nil {
		t.Errorf("read times = %v and %v, want %v and none", got.LongMarginReadAt, got.ShortMarginReadAt, at)
	}

	p.ShortMarginReadAt = &at
	if err := ps.UpdatePosition(context.Background(), p, dealEventFor(p, domain.EventOpened)); err != nil {
		t.Fatal(err)
	}
	if got := positionNow(t, ps, p); got.ShortMarginReadAt == nil || !got.ShortMarginReadAt.Equal(at) {
		t.Errorf("short read time = %v, want %v", got.ShortMarginReadAt, at)
	}
}
