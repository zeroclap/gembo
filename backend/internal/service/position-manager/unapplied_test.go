package positionmanager

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// These are of issue #362: the fills of a size change that the process stopped
// in the middle of reach the position at the next start, once.

// interrupted is a position of 0.1 a leg with a size change of 0.05 a leg that
// the venues made and the position does not show. status is what each order's
// record says, "submitted" for one that was still out.
func interrupted(t *testing.T, action, status string) (*ordersFixture, *domain.Position) {
	t.Helper()
	f := newOrdersFixture()
	p := heldPosition(domain.PositionStatusOpen)
	f.ps.positions[p.ID] = p
	held := "0.15"
	if action == "close" {
		held = "0.05"
	}
	for _, leg := range []struct {
		name  string
		venue *fakeVenue
	}{{"long", f.bybit}, {"short", f.okx}} {
		rec := orderIntent(p, leg.name, action, dec("0.05"))
		rec.Unapplied = true
		rec.ClientOrderID = "gmb-" + leg.name
		if _, err := leg.venue.order(rec.Side, 0.05, rec.ClientOrderID, action == "close"); err != nil {
			t.Fatal(err)
		}
		rec.Status = status
		if status == "closed" {
			rec.FilledQty, rec.FilledBaseQty = dec("0.05"), dec("0.05")
			rec.AveragePrice = dec("50000")
		}
		if err := f.ps.CreateOrder(context.Background(), &rec); err != nil {
			t.Fatal(err)
		}
		leg.venue.fetchedPosition = &base.ExchangePosition{Symbol: p.Symbol, Contracts: dec(held), EntryPrice: dec("50000")}
	}
	return f, p
}

func unapplied(t *testing.T, ps *mockPositionStore) int {
	t.Helper()
	orders, err := ps.ListUnappliedOrders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(orders)
}

func TestStartupAppliesTheFillsOfAnInterruptedSizeChange(t *testing.T) {
	for _, action := range []string{"open", "close"} {
		for _, status := range []string{"submitted", "closed"} {
			t.Run(action+" "+status, func(t *testing.T) {
				f, p := interrupted(t, action, status)
				want := "0.15"
				if action == "close" {
					want = "0.05"
				}
				placed := len(f.bybit.callList()) + len(f.okx.callList())

				// Twice: a second start adds nothing.
				for range 2 {
					if err := f.tr.reconcileOnStartup(context.Background()); err != nil {
						t.Fatal(err)
					}
					got := f.ps.positions[p.ID]
					for name, q := range map[string]string{
						"long": got.LongFilledQty.String(), "short": got.ShortFilledQty.String(),
						"long base": got.LongFilledBaseQty.String(), "requested": got.RequestedBaseQty.String(),
					} {
						if q != want {
							t.Fatalf("%s = %s, want %s", name, q, want)
						}
					}
					if got.Status != domain.PositionStatusOpen {
						t.Fatalf("status = %s, want open", got.Status)
					}
					if n := unapplied(t, f.ps); n != 0 {
						t.Fatalf("%d orders still unapplied", n)
					}
				}
				// The venues agree with the record, so nothing is sent to "fix" them.
				if n := len(f.bybit.callList()) + len(f.okx.callList()); n != placed {
					t.Errorf("startup sent %d orders", n-placed)
				}
				if got := f.ps.positions[p.ID].ErrorMessage; got != interruptedNote {
					t.Errorf("position says %q", got)
				}
			})
		}
	}
}

func TestStartupAppliesTheOneLegThatFilled(t *testing.T) {
	f, p := interrupted(t, "open", "closed")
	// The short order was never accepted.
	f.ps.orders[1].Status, f.ps.orders[1].FilledQty = orderFailed, dec("0")
	f.okx.fetchedPosition.Contracts = dec("0.1")

	if err := f.tr.reconcileOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.ps.positions[p.ID]
	if got.LongFilledQty.String() != "0.15" || got.ShortFilledQty.String() != "0.1" || got.RequestedBaseQty.String() != "0.1" {
		t.Errorf("legs %s/%s requested %s, want 0.15/0.1 of 0.1", got.LongFilledQty, got.ShortFilledQty, got.RequestedBaseQty)
	}
	if !strings.Contains(got.ErrorMessage, "unequal") {
		t.Errorf("position says %q", got.ErrorMessage)
	}
	if n := unapplied(t, f.ps); n != 0 {
		t.Errorf("%d orders still unapplied", n)
	}
}

func TestStartupLeavesAnOrderItCannotAskFor(t *testing.T) {
	f, p := interrupted(t, "open", "submitted")
	f.bybit.lookupErr, f.okx.lookupErr = errors.New("timeout"), errors.New("timeout")

	if err := f.tr.reconcileOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.ps.positions[p.ID]; got.LongFilledQty.String() != "0.1" {
		t.Errorf("long = %s, want it unchanged", got.LongFilledQty)
	}
	if n := unapplied(t, f.ps); n != 2 {
		t.Errorf("%d orders unapplied, want 2 to look at again", n)
	}
}

func TestStartupMarksTheOrdersOfAClosedPosition(t *testing.T) {
	f, p := interrupted(t, "open", "closed")
	p.Status = domain.PositionStatusClosed

	if err := f.tr.reconcileOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.ps.positions[p.ID]; got.LongFilledQty.String() != "0.1" || got.Status != domain.PositionStatusClosed {
		t.Errorf("long = %s status %s, want a closed position left as it is", got.LongFilledQty, got.Status)
	}
	if n := unapplied(t, f.ps); n != 0 {
		t.Errorf("%d orders still unapplied", n)
	}
}

// A size change that completes leaves nothing to apply.
func TestASizeChangeLeavesNothingUnapplied(t *testing.T) {
	for _, action := range []string{domain.SizeActionIncrease, domain.SizeActionReduce} {
		ps, v := newMockPositionStore(), newVenues()
		p := heldPosition(domain.PositionStatusOpen)
		ps.positions[p.ID] = p
		tr, _ := guardedTrader(ps, v, openSettings())

		resize(action)(t, tr, p)

		if len(ps.orders) != 2 || unapplied(t, ps) != 0 {
			t.Errorf("%s: %d orders, %d unapplied, want 2 and 0", action, len(ps.orders), unapplied(t, ps))
		}
	}
}
