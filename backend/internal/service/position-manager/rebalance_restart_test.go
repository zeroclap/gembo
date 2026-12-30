package positionmanager

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// These are of issue #368: a rebalance that the position does not show yet,
// after a restart or a call whose result was not known, is not sent again.

var errStopped = errors.New("the process has stopped")

// rowStore is the mock with rows of its own, as a database has them: what a
// caller holds and changes is not stored until it is written. A process that
// stops writes nothing more.
type rowStore struct {
	*mockPositionStore
	noPositions, noOrders atomic.Bool
}

func newRowStore() *rowStore { return &rowStore{mockPositionStore: newMockPositionStore()} }

func (s *rowStore) row(p *domain.Position) *domain.Position {
	if p == nil {
		return nil
	}
	row := *p
	return &row
}

func (s *rowStore) GetPosition(ctx context.Context, userID, id string) (*domain.Position, error) {
	p, err := s.mockPositionStore.GetPosition(ctx, userID, id)
	return s.row(p), err
}

func (s *rowStore) ChangePosition(ctx context.Context, userID, id string, change store.PositionChange) (*domain.Position, error) {
	if s.noPositions.Load() {
		return nil, errStopped
	}
	p, err := s.mockPositionStore.ChangePosition(ctx, userID, id, change)
	return s.row(p), err
}

func (s *rowStore) UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error {
	if s.noPositions.Load() {
		return errStopped
	}
	return s.mockPositionStore.UpdatePosition(ctx, s.row(p), events...)
}

func (s *rowStore) ApplyFills(ctx context.Context, userID string, p *domain.Position, orderIDs []string,
	events ...domain.DealEvent) error {
	if s.noPositions.Load() {
		return errStopped
	}
	return s.mockPositionStore.ApplyFills(ctx, userID, s.row(p), orderIDs, events...)
}

func (s *rowStore) UpdateOrder(ctx context.Context, o *domain.ExchangeOrder) error {
	if s.noOrders.Load() {
		return errStopped
	}
	return s.mockPositionStore.UpdateOrder(ctx, o)
}

// rebalanceFixture is a position of 0.1 a leg whose long leg was cut to 0.05 at
// its venue, by hand, so that the short is to be reduced to match.
type rebalanceFixture struct {
	ps         *rowStore
	tr         *Trader
	bybit, okx *fakeVenue
}

func newRebalanceFixture() *rebalanceFixture {
	ps := newRowStore()
	bybit, okx := newFakeVenue("bybit"), newFakeVenue("okx")
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	bybit.fetchedPosition = venueHolds("0.05")
	okx.fetchedPosition = venueHolds("0.1")
	return &rebalanceFixture{ps: ps, tr: newTestTrader(ps, bybit, okx), bybit: bybit, okx: okx}
}

// restart is the same database and venues under a new process.
func (f *rebalanceFixture) restart(t *testing.T) {
	t.Helper()
	f.ps.noPositions.Store(false)
	f.ps.noOrders.Store(false)
	f.tr = newTestTrader(f.ps, f.bybit, f.okx)
	if err := f.tr.reconcileOnStartup(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func (f *rebalanceFixture) event(t *testing.T, exchangeID, contracts string) {
	t.Helper()
	if err := f.tr.handlePositionEvent(context.Background(), eventOn(exchangeID, contracts)); err != nil {
		t.Fatalf("handle event: %v", err)
	}
}

// amounts is what a venue was asked to reduce by, and fails on an order that
// opens.
func amounts(t *testing.T, v *fakeVenue) []float64 {
	t.Helper()
	var out []float64
	for _, c := range v.callList() {
		if !c.reduceOnly {
			t.Errorf("%s was sent an order that opens: %+v", v.id, c)
		}
		out = append(out, c.amount)
	}
	return out
}

// want checks the position and that every fill is on it.
func (f *rebalanceFixture) want(t *testing.T, long, short string) {
	t.Helper()
	p, err := f.ps.GetPosition(context.Background(), "test-user-id", "pos-1")
	if err != nil {
		t.Fatal(err)
	}
	if !p.LongFilledQty.Equal(dec(long)) || !p.ShortFilledQty.Equal(dec(short)) {
		t.Errorf("legs %s and %s, want %s and %s", p.LongFilledQty, p.ShortFilledQty, long, short)
	}
	if p.Status != domain.PositionStatusPartiallyOpen {
		t.Errorf("status %s, want partially_open", p.Status)
	}
	if n := unapplied(t, f.ps.mockPositionStore); n != 0 {
		t.Errorf("%d orders whose fills the position does not have", n)
	}
}

func TestARestartDuringARebalanceReducesTheOtherLegOnce(t *testing.T) {
	stops := map[string]func(*rowStore){
		"the position was not written": func(s *rowStore) { s.noPositions.Store(true) },
		"nor was the order's result": func(s *rowStore) {
			s.noPositions.Store(true)
			s.noOrders.Store(true)
		},
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			f := newRebalanceFixture()
			f.okx.script = func(n int, _ venueCall) callResult {
				if n == 1 {
					f.okx.fetchedPosition = venueHolds("0.05")
					stop(f.ps)
				}
				return takes
			}
			f.event(t, "bybit", "0.05")

			f.restart(t)

			wantAmounts(t, "okx", amounts(t, f.okx), 0.05)
			wantAmounts(t, "bybit", amounts(t, f.bybit))
			f.want(t, "0.05", "0.05")
		})
	}
}

// What the order did not fill before it was cancelled is still to be reduced,
// and no more than that.
func TestARestartAfterAPartlyFilledRebalanceReducesTheRest(t *testing.T) {
	f := newRebalanceFixture()
	f.okx.part = 0.02
	f.okx.script = func(n int, _ venueCall) callResult {
		if n > 1 {
			return takes
		}
		f.okx.fetchedPosition = venueHolds("0.08")
		f.ps.noPositions.Store(true)
		return partFills
	}
	f.event(t, "bybit", "0.05")

	f.restart(t)

	wantAmounts(t, "okx", amounts(t, f.okx), 0.05, 0.03)
	wantAmounts(t, "bybit", amounts(t, f.bybit))
	f.want(t, "0.05", "0.05")
}

// While the venue cannot say what became of the reduction, nothing more is
// reduced, on either leg, whatever is seen of them.
func TestNothingIsRebalancedWhileAnOrderIsUnknown(t *testing.T) {
	cases := map[string]func(t *testing.T, f *rebalanceFixture){
		"after a call that failed": func(t *testing.T, f *rebalanceFixture) {
			f.okx.script = func(int, venueCall) callResult { return takesThenFails }
			f.okx.lookupErr = errors.New("lookup: connection refused")
			f.event(t, "bybit", "0.05")
		},
		"after a restart": func(t *testing.T, f *rebalanceFixture) {
			f.okx.script = func(int, venueCall) callResult {
				f.ps.noPositions.Store(true)
				f.ps.noOrders.Store(true)
				return takes
			}
			f.event(t, "bybit", "0.05")
			f.okx.lookupErr = errors.New("lookup: connection refused")
			f.restart(t)
		},
	}
	for name, begin := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRebalanceFixture()
			begin(t, f)
			// The order did reach the venue, which now shows it.
			f.okx.fetchedPosition = venueHolds("0.05")

			f.event(t, "bybit", "0.05")
			f.event(t, "okx", "0.05")
			wantAmounts(t, "okx", amounts(t, f.okx), 0.05)
			wantAmounts(t, "bybit", amounts(t, f.bybit))
			if got := f.ps.positions["pos-1"].ErrorMessage; !strings.Contains(got, "is unknown: check the venue") {
				t.Errorf("position says %q", got)
			}

			// The venue can be asked again.
			f.okx.lookupErr = nil
			f.event(t, "bybit", "0.05")
			f.event(t, "okx", "0.05")

			wantAmounts(t, "okx", amounts(t, f.okx), 0.05)
			wantAmounts(t, "bybit", amounts(t, f.bybit))
			f.want(t, "0.05", "0.05")
			if got := f.ps.positions["pos-1"].ErrorMessage; got != "" && got != interruptedNote {
				t.Errorf("position still says %q", got)
			}
		})
	}
}

// An order that the venue turns out never to have had is made again, once.
func TestARebalanceThatNeverArrivedIsSentAgain(t *testing.T) {
	f := newRebalanceFixture()
	f.okx.script = func(n int, _ venueCall) callResult {
		if n == 1 {
			return loses
		}
		return takes
	}
	f.okx.lookupErr = errors.New("lookup: connection refused")
	f.event(t, "bybit", "0.05")

	f.okx.lookupErr = nil
	f.event(t, "bybit", "0.05")
	f.event(t, "bybit", "0.05")

	wantAmounts(t, "okx", amounts(t, f.okx), 0.05, 0.05)
	if n := f.okx.has(); n != 1 {
		t.Errorf("okx has %d orders, want 1", n)
	}
	f.want(t, "0.05", "0.05")
}
