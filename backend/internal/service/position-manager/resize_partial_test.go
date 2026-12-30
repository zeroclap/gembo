package positionmanager

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// These are of issue #369: what a leg of a size change filled before it failed
// is on the position when the change ends, so that a close takes it off the
// venue.

// resizeFixture is a position of 0.1 a leg and a size change of 0.05 a leg.
func resizeFixture() *ordersFixture {
	f := newOrdersFixture()
	f.ps.positions["pos-1"] = heldPosition(domain.PositionStatusOpen)
	return f
}

func (f *ordersFixture) change(t *testing.T, action string) {
	t.Helper()
	resize(action)(t, f.tr, heldPosition(domain.PositionStatusOpen))
}

func (f *ordersFixture) wantLegs(t *testing.T, long, short string) domain.Position {
	t.Helper()
	p := f.position("pos-1")
	for _, leg := range []struct {
		name, want string
		got        string
	}{
		{"long", long, p.LongFilledQty.String()}, {"short", short, p.ShortFilledQty.String()},
		{"long base", long, p.LongFilledBaseQty.String()}, {"short base", short, p.ShortFilledBaseQty.String()},
	} {
		if leg.got != leg.want {
			t.Errorf("%s holds %s, want %s", leg.name, leg.got, leg.want)
		}
	}
	return p
}

func TestAPartlyFilledLegOfAFailedSizeChangeIsOnThePosition(t *testing.T) {
	tests := []struct {
		name, action string
		long, short  string
		status       domain.PositionStatus
		// closes is what a close of the position then takes off each venue.
		closes [2]float64
		// partLong cuts the long order short too.
		partLong bool
	}{
		{"increase", domain.SizeActionIncrease, "0.15", "0.12", domain.PositionStatusOpen, [2]float64{0.15, 0.12}, false},
		{"reduce", domain.SizeActionReduce, "0.05", "0.08", domain.PositionStatusPartiallyOpen, [2]float64{0.05, 0.08}, false},
		{"increase, both legs", domain.SizeActionIncrease, "0.12", "0.12", domain.PositionStatusOpen, [2]float64{0.12, 0.12}, true},
		{"reduce, both legs", domain.SizeActionReduce, "0.08", "0.08", domain.PositionStatusOpen, [2]float64{0.08, 0.08}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := resizeFixture()
			f.okx.part, f.bybit.part = 0.02, 0.02
			f.okx.script = func(n int, _ venueCall) callResult {
				if n == 1 {
					return partFills
				}
				return takes
			}
			if tt.partLong {
				f.bybit.script = f.okx.script
			}

			f.change(t, tt.action)

			p := f.wantLegs(t, tt.long, tt.short)
			if p.Status != tt.status {
				t.Errorf("status %s, want %s", p.Status, tt.status)
			}
			if !strings.HasPrefix(p.ErrorMessage, "size ") || !strings.Contains(p.ErrorMessage, "canceled") {
				t.Errorf("position says %q", p.ErrorMessage)
			}
			if strings.Contains(p.ErrorMessage, "result is unknown") {
				t.Errorf("the venue said the order was canceled, and the position says %q", p.ErrorMessage)
			}
			if got := f.ps.kinds(); !slices.Equal(got, kinds(domain.EventSizeChanged, domain.EventSizeFailed)) {
				t.Errorf("events %v", got)
			}
			if n := unapplied(t, f.ps); n != 0 {
				t.Errorf("%d orders whose fills the position does not have", n)
			}

			// The close is sized from the record, and leaves nothing behind.
			sent := [2]int{len(f.bybit.callList()), len(f.okx.callList())}
			closing := f.ps.positions["pos-1"]
			closing.Status = domain.PositionStatusClosing
			f.ps.written["pos-1"] = domain.PositionStatusClosing
			if err := f.tr.executeClose(context.Background(), "test-user-id", "pos-1"); err != nil {
				t.Fatalf("close: %v", err)
			}
			for i, v := range []*fakeVenue{f.bybit, f.okx} {
				calls := v.callList()[sent[i]:]
				if len(calls) != 1 || calls[0].amount != tt.closes[i] {
					t.Errorf("%s was asked to close %+v, want %v", v.id, calls, tt.closes[i])
				}
			}
		})
	}
}

// The short order is refused, and the order that puts the long back fills only
// partly: the long keeps what was not put back.
func TestAPartlyFilledPutBackIsOnThePosition(t *testing.T) {
	f := resizeFixture()
	f.bybit.part = 0.02
	f.bybit.script = func(n int, _ venueCall) callResult {
		if n == 2 {
			return partFills
		}
		return takes
	}
	f.okx.script = func(int, venueCall) callResult { return refuses }

	f.change(t, domain.SizeActionIncrease)

	p := f.wantLegs(t, "0.13", "0.1")
	if !strings.Contains(p.ErrorMessage, "the legs are unequal") {
		t.Errorf("position says %q", p.ErrorMessage)
	}
	if n := unapplied(t, f.ps); n != 0 {
		t.Errorf("%d orders whose fills the position does not have", n)
	}
}

// An order that still rests when the change gives up on it may fill further:
// nothing of it is counted, and it is left to be asked for again.
func TestALegWithoutAResultIsNotCounted(t *testing.T) {
	was := maxPolls
	maxPolls = 2
	t.Cleanup(func() { maxPolls = was })

	f := resizeFixture()
	f.okx.part = 0.02
	f.okx.script = func(int, venueCall) callResult { return rests }

	f.change(t, domain.SizeActionIncrease)

	p := f.wantLegs(t, "0.15", "0.1")
	if !strings.Contains(p.ErrorMessage, "result is unknown") {
		t.Errorf("position says %q", p.ErrorMessage)
	}
	if n := unapplied(t, f.ps); n != 1 {
		t.Errorf("%d unapplied orders, want the one that rests", n)
	}
	if n := len(f.okx.callList()); n != 1 {
		t.Errorf("okx received %d order calls, want 1", n)
	}
}
