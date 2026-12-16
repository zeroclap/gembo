package positionmanager

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// A leg that a venue may still hold after an open or an auto-close did not
// complete stays on a position that is counted by the order guard, listed by
// flatten and open to being closed: never on a failed or closed one.

// faultyVenue refuses what it is told to.
type faultyVenue struct {
	*mockTradingExchange
	createFrom int // the first opening order it refuses; 0 refuses none
	creates    int
	closeErr   error
	fetchErr   error // of FetchPosition
	halfCloses bool  // a close fills half and is then cancelled
	closesAll  bool  // after a close it holds nothing
	closing    bool
}

func (v *faultyVenue) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	v.creates++
	if v.createFrom > 0 && v.creates >= v.createFrom {
		return nil, errVenueNo
	}
	v.closing = false
	return v.mockTradingExchange.CreateMarketOrder(ctx, symbol, side, amount, clientOrderID)
}

func (v *faultyVenue) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	if v.closeErr != nil {
		return nil, v.closeErr
	}
	v.closing = true
	if v.closesAll {
		v.fetchedPosition = nil
	}
	return v.mockTradingExchange.CloseMarketOrder(ctx, symbol, side, amount, clientOrderID)
}

func (v *faultyVenue) FetchOrder(ctx context.Context, id, symbol string) (*domain.ExchangeOrder, error) {
	o, err := v.mockTradingExchange.FetchOrder(ctx, id, symbol)
	if err == nil && v.closing && v.halfCloses {
		o.Status, o.FilledQty = "canceled", o.FilledQty.Div(dec("2"))
	}
	return o, err
}

func (v *faultyVenue) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	if v.fetchErr != nil {
		return nil, v.fetchErr
	}
	return v.mockTradingExchange.FetchPosition(ctx, symbol)
}

func faultyVenues() (*faultyVenue, *faultyVenue) {
	v := newVenues()
	return &faultyVenue{mockTradingExchange: v.bybit}, &faultyVenue{mockTradingExchange: v.okx}
}

func wantNotUndone(t *testing.T, p *domain.Position, status domain.PositionStatus, long, short string) {
	t.Helper()
	if p.Status != status || p.CloseReason != domain.CloseReasonFailed {
		t.Errorf("status %s, close reason %q; want %s and %s", p.Status, p.CloseReason, status, domain.CloseReasonFailed)
	}
	if l, s := legBaseQty(p, "long"), legBaseQty(p, "short"); !l.Equal(dec(long)) || !s.Equal(dec(short)) {
		t.Errorf("holds long %s, short %s; want %s and %s", l, s, long, short)
	}
	if !strings.HasPrefix(p.ErrorMessage, openNotUndoneNote) {
		t.Errorf("message %q does not start with %q", p.ErrorMessage, openNotUndoneNote)
	}
}

func orderStatuses(ps *mockPositionStore) map[string]int {
	got := map[string]int{}
	for _, o := range ps.orders {
		got[o.Leg+" "+o.Action+" "+o.Status]++
	}
	return got
}

func TestAnOpenWhoseRollbackFailsStaysHeld(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("open", domain.SizeTypeQuantity, "0.01", "", 0)
	ps.positions[p.ID] = p
	long, short := faultyVenues()
	short.createFrom, long.closeErr = 1, errVenueNo
	tr := newTestTrader(ps, long, short)
	state := setGuard(tr, openSettings())

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); !errors.Is(err, errVenueNo) {
		t.Fatalf("error %v, want the venue's", err)
	}

	wantNotUndone(t, p, domain.PositionStatusPartiallyOpen, "0.01", "0")
	if !strings.Contains(p.ErrorMessage, "short leg") || !strings.Contains(p.ErrorMessage, "rollback: close long leg") ||
		strings.Contains(p.ErrorMessage, "\n") {
		t.Errorf("message %q, want both failures on one line", p.ErrorMessage)
	}
	if !p.LongEntryPrice.Equal(dec("50000")) || p.OpenedAt == nil {
		t.Errorf("entry price %s, opened at %v", p.LongEntryPrice, p.OpenedAt)
	}
	if u := usageOf(t, tr, state); u.OpenPositions != 1 || !u.VenueGrossNotional["bybit"].IsPositive() {
		t.Errorf("usage %+v, want the leg counted on bybit", u)
	}
	if got := orderStatuses(ps); got["long open closed"] != 1 || got["short open failed"] != 1 || got["long close failed"] != 1 {
		t.Errorf("order records %v", got)
	}

	long.closeErr = nil
	closeAgain(t, tr, p)
	if n, m := len(long.createdOrders), len(short.createdOrders); n != 2 || m != 0 {
		t.Errorf("bybit received %d orders and okx %d, want the open, its close and nothing", n, m)
	}
}

func TestAnOpenWhoseRollbackFillsInPartHoldsTheRest(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("open", domain.SizeTypeQuantity, "0.01", "", 0)
	ps.positions[p.ID] = p
	long, short := faultyVenues()
	long.createFrom, short.halfCloses = 1, true
	tr := newTestTrader(ps, long, short)
	state := setGuard(tr, openSettings())

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("expected an error")
	}
	wantNotUndone(t, p, domain.PositionStatusPartiallyOpen, "0", "0.005")
	if len(state.realized) != 1 {
		t.Errorf("%d realized entries, want the half that closed", len(state.realized))
	}
}

func TestASteppedOpenKeepsWhatAFailedStepLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		failsAt int    // the step whose short order is refused
		long    string // held on the long leg afterwards
		short   string
		steps   int
	}{
		"the first step": {failsAt: 1, long: "0.01", short: "0", steps: 0},
		"a later step":   {failsAt: 2, long: "0.02", short: "0.01", steps: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := pendingPosition("stepped", domain.SizeTypeQuantity, "0.02", "0.01", 2)
			ps.positions[p.ID] = p
			long, short := faultyVenues()
			short.createFrom, long.closeErr = tc.failsAt, errVenueNo
			tr := newTestTrader(ps, long, short)

			if err := tr.executeOpen(context.Background(), p.UserID, p.ID); !errors.Is(err, errVenueNo) {
				t.Fatalf("error %v, want the venue's", err)
			}
			wantNotUndone(t, p, domain.PositionStatusPartiallyOpen, tc.long, tc.short)
			if p.StepsCompleted != tc.steps || p.StopReason != domain.StopReasonStepFailed {
				t.Errorf("steps %d, stop reason %q", p.StepsCompleted, p.StopReason)
			}
			if !p.LongEntryPrice.Equal(dec("50000")) {
				t.Errorf("long entry price %s", p.LongEntryPrice)
			}
		})
	}
}

func TestAttemptRollbackKeepsWhatAVenueMayHold(t *testing.T) {
	// The three ways an opening order can end: filled, refused by the call, and
	// accepted with no word of how it ended.
	filled := func(o *domain.ExchangeOrder) {
		o.ExchangeOrderID, o.Status, o.FilledQty, o.AveragePrice = "id", "closed", dec("0.1"), dec("50000")
	}
	refused := func(o *domain.ExchangeOrder) { o.Status = "failed" }
	unfinished := func(o *domain.ExchangeOrder) { o.ExchangeOrderID, o.Status = "id", "submitted" }
	half := func(o *domain.ExchangeOrder) {
		o.ExchangeOrderID, o.Status, o.FilledQty = "id", "canceled", dec("0.05")
	}
	type venue struct {
		holds    *base.ExchangePosition
		fetchErr error
		closeErr error
	}
	holds := venue{holds: venueHolds("0.1")}
	blind := venue{fetchErr: errVenueNo}
	for name, tc := range map[string]struct {
		long, short       func(*domain.ExchangeOrder)
		bybit, okx        venue
		others            bool   // another position holds 0.1 a leg on the same venues
		sent              string // the closes sent
		leftLong, leftShr string
		problem           string
	}{
		"a lone fill is closed":      {long: filled, short: refused, sent: "bybit sell 0.1"},
		"a refused close leaves it":  {long: filled, short: refused, bybit: venue{closeErr: errVenueNo}, leftLong: "0.1", problem: "rollback"},
		"a partial fill stays":       {long: filled, short: half, sent: "bybit sell 0.1", leftShr: "0.05"},
		"an unfinished order filled": {long: filled, short: unfinished, okx: holds, sent: "bybit sell 0.1", leftShr: "0.1"},
		"an unfinished one did not":  {long: filled, short: unfinished, sent: "bybit sell 0.1"},
		"an unfinished one, no answer": {
			long: filled, short: unfinished, okx: blind, sent: "bybit sell 0.1", leftShr: "0.1", problem: "may be held, check okx",
		},
		"no call got through, no answer": {
			long: refused, short: refused, bybit: blind, okx: blind, leftLong: "0.1", leftShr: "0.1", problem: "may be held",
		},
		"a refused call reached the venue": {long: refused, short: refused, okx: holds, sent: "okx buy 0.1"},
		"both refused calls did":           {long: refused, short: refused, bybit: holds, okx: holds, leftLong: "0.1", leftShr: "0.1"},
		"what they hold is another's":      {long: refused, short: refused, bybit: holds, okx: holds, others: true},
		"more than was ordered": {
			long: refused, short: refused, okx: venue{holds: venueHolds("0.3")}, sent: "okx buy 0.1",
		},
		"the other side": {
			long: refused, short: refused,
			okx: venue{holds: &base.ExchangePosition{Side: domain.PositionSideLong, Contracts: dec("0.1")}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := heldPosition(domain.PositionStatusOpening)
			emptyOut(p, "long")
			emptyOut(p, "short")
			ps.positions[p.ID] = p
			if tc.others {
				other := heldPosition(domain.PositionStatusOpen)
				other.ID = "other"
				ps.positions[other.ID] = other
			}
			long, short := faultyVenues()
			for v, set := range map[*faultyVenue]venue{long: tc.bybit, short: tc.okx} {
				v.fetchedPosition, v.fetchErr, v.closeErr = set.holds, set.fetchErr, set.closeErr
			}
			tr := newTestTrader(ps, long, short)
			legs := [2]*openLeg{}
			for i, l := range []struct {
				name string
				v    *faultyVenue
				set  func(*domain.ExchangeOrder)
			}{{"long", long, tc.long}, {"short", short, tc.short}} {
				order := orderIntent(p, l.name, "open", dec("0.1"))
				l.set(&order)
				legs[i] = &openLeg{exch: l.v, order: &order}
			}

			left, _, err := tr.attemptRollback(operatorCtx(), p, legs[0], legs[1])

			var sent []string
			for _, v := range []*faultyVenue{long, short} {
				for _, o := range v.createdOrders {
					sent = append(sent, v.id+" "+string(o.side)+" "+decimal.NewFromFloat(o.amount).String())
				}
			}
			if got := strings.Join(sent, ", "); got != tc.sent {
				t.Errorf("sent %q, want %q", got, tc.sent)
			}
			got := map[string]string{}
			for _, f := range left {
				got[f.leg] = f.order.FilledQty.String()
			}
			if got["long"] != tc.leftLong || got["short"] != tc.leftShr {
				t.Errorf("left %v, want long %q short %q", got, tc.leftLong, tc.leftShr)
			}
			if tc.problem == "" && err != nil || tc.problem != "" && (err == nil || !strings.Contains(err.Error(), tc.problem)) {
				t.Errorf("error %v, want %q", err, tc.problem)
			}
		})
	}
}

func TestReconcileKeepsALoneLegItCannotClose(t *testing.T) {
	for _, leg := range []string{"long", "short"} {
		t.Run(leg, func(t *testing.T) {
			ps := newMockPositionStore()
			p := stuckOpening()
			ps.positions[p.ID] = p
			long, short := faultyVenues()
			held, wantLong, wantShort := long, "0.1", "0"
			if leg == "short" {
				held, wantLong, wantShort = short, "0", "0.1"
			}
			held.fetchedPosition, held.closeErr = venueHolds("0.1"), errVenueNo
			tr := newTestTrader(ps, long, short)
			state := setGuard(tr, openSettings())

			if err := tr.recoverStuckOpening(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantNotUndone(t, ps.positions[p.ID], domain.PositionStatusPartiallyOpen, wantLong, wantShort)
			if u := usageOf(t, tr, state); u.OpenPositions != 1 {
				t.Errorf("usage %+v, want the position counted", u)
			}
		})
	}
}

func TestReconcileLeavesAnOpeningItCannotLookAt(t *testing.T) {
	ps := newMockPositionStore()
	p := stuckOpening()
	ps.positions[p.ID] = p
	tr := newTestTrader(ps, newVenues().okx) // no client or credential for bybit

	if err := tr.recoverStuckOpening(context.Background()); err != nil {
		t.Fatal(err)
	}
	p = ps.positions[p.ID]
	if p.Status != domain.PositionStatusOpening || !strings.Contains(p.ErrorMessage, "next start") {
		t.Errorf("status %s, message %q; want still opening", p.Status, p.ErrorMessage)
	}
}

func TestReconcileDoesNotSellAgainOnAShortItCannotClose(t *testing.T) {
	ps := newMockPositionStore()
	p := stuckOpening()
	ps.positions[p.ID] = p
	long, short := faultyVenues()
	long.fetchedPosition, short.fetchedPosition = venueHolds("0.1"), venueHolds("0.07")
	short.closeErr = errVenueNo
	tr := newTestTrader(ps, long, short)

	if err := tr.recoverStuckOpening(context.Background()); err != nil {
		t.Fatal(err)
	}
	p = ps.positions[p.ID]
	if short.creates != 0 {
		t.Errorf("okx received %d more sells", short.creates)
	}
	if p.Status != domain.PositionStatusOpen || !p.ShortFilledQty.Equal(dec("0.07")) || !strings.Contains(p.ErrorMessage, "unequal") {
		t.Errorf("status %s, short %s, message %q", p.Status, p.ShortFilledQty, p.ErrorMessage)
	}
}

func TestReconcileRecordsAShortThatWasNotReopened(t *testing.T) {
	ps := newMockPositionStore()
	p := stuckOpening()
	ps.positions[p.ID] = p
	long, short := faultyVenues()
	long.fetchedPosition, short.fetchedPosition = venueHolds("0.1"), venueHolds("0.07")
	short.createFrom, short.closesAll = 1, true
	tr := newTestTrader(ps, long, short)

	if err := tr.recoverStuckOpening(context.Background()); err != nil {
		t.Fatal(err)
	}
	p = ps.positions[p.ID]
	if p.Status != domain.PositionStatusPartiallyOpen || !p.ShortFilledQty.IsZero() || !p.LongFilledQty.Equal(dec("0.1")) {
		t.Errorf("status %s, long %s, short %s", p.Status, p.LongFilledQty, p.ShortFilledQty)
	}
}

// The long leg is closed at its venue, and the short one cannot be.
func TestAnAutoCloseThatFailsKeepsThePositionHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(short *faultyVenue)
		short   string
	}{
		"the order is refused": {breakIt: func(v *faultyVenue) { v.closeErr = errVenueNo }, short: "0.1"},
		"half of it fills":     {breakIt: func(v *faultyVenue) { v.halfCloses = true }, short: "0.05"},
	} {
		t.Run(name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := heldPosition(domain.PositionStatusOpen)
			ps.positions[p.ID] = p
			long, short := faultyVenues()
			tc.breakIt(short)
			tr := newTestTrader(ps, long, short)
			state := setGuard(tr, openSettings())
			closed := func() {
				t.Helper()
				if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", "0")); err != nil {
					t.Fatal(err)
				}
			}

			closed()
			got := ps.positions[p.ID]
			wantHeld(t, got, domain.PositionStatusPartiallyOpen, "0", tc.short)
			if u := usageOf(t, tr, state); u.OpenPositions != 1 || len(u.VenueGrossNotional) != 1 {
				t.Errorf("usage %+v, want exposure on okx only", u)
			}

			// The next report of the same leg sends nothing.
			sent := len(short.createdOrders)
			closed()
			if len(short.createdOrders) != sent {
				t.Error("the auto-close was sent again by itself")
			}

			short.closeErr, short.halfCloses = nil, false
			closeAgain(t, tr, ps.positions[p.ID])
			if len(long.createdOrders) != 0 {
				t.Errorf("bybit received %v", long.createdOrders)
			}
		})
	}
}

func TestAnAutoCloseThatCannotReachTheVenueKeepsThePositionHeld(t *testing.T) {
	ps := newMockPositionStore()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	tr := newTestTrader(ps, newVenues().bybit) // no client or credential for okx

	if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", "0")); err != nil {
		t.Fatal(err)
	}
	wantHeld(t, ps.positions[p.ID], domain.PositionStatusPartiallyOpen, "0", "0.1")
}

func TestNothingIsSentToRebalanceAnEmptyLeg(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusPartiallyOpen)
	emptyOut(p, "short")
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())

	if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", "0.05")); err != nil {
		t.Fatal(err)
	}
	if got := v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	if got := ps.positions[p.ID]; !legBaseQty(got, "long").Equal(dec("0.05")) {
		t.Errorf("long %s, want what the venue reported", legBaseQty(got, "long"))
	}
}
