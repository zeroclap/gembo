package positionmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

// These tests are for issue #67: an order whose call failed after the venue
// accepted it is found by its client order ID, never sent twice, and never
// rolled back around while it may exist.

// callResult is how a venue takes one order call.
type callResult int

const (
	// takes places the order and answers.
	takes callResult = iota
	// takesThenFails places the order, and the call fails with a timeout: the
	// case of the issue.
	takesThenFails
	// loses never gets the call, which fails with a timeout.
	loses
	// refuses answers that it will not place the order.
	refuses
	// partFills places the order, which is cancelled after the venue's part of
	// it filled.
	partFills
	// rests places the order, of which the venue's part has filled and the rest
	// stays open.
	rests
)

var errTimeout = errors.New("i/o timeout")

// venueCall is one order call a venue received.
type venueCall struct {
	clientID   string
	reduceOnly bool
	side       domain.OrderSide
	amount     float64
}

// fakeVenue is a venue that keeps the orders it places, by client order ID, and
// refuses a second order with one, as the real ones do. Its mockTradingExchange
// is only there for what is not about orders.
type fakeVenue struct {
	*mockTradingExchange

	mu    sync.Mutex
	held  map[string]*domain.ExchangeOrder // by client order ID
	byID  map[string]*domain.ExchangeOrder // by the venue's order ID
	calls []venueCall

	// script says how the n-th order call (from 1) goes; nil takes every call.
	script func(n int, c venueCall) callResult
	// part is how much of an order that partFills or rests fills, in contracts.
	part float64
	// hideLookups makes the first n lookups answer "no such order" even when the
	// venue has it: a venue that lags behind its own accepted order.
	hideLookups int
	// lookupErr, while set, fails every lookup: the venue cannot be asked.
	lookupErr error
	lookups   int
}

func newFakeVenue(id string) *fakeVenue {
	return &fakeVenue{
		mockTradingExchange: &mockTradingExchange{id: id},
		held:                map[string]*domain.ExchangeOrder{},
		byID:                map[string]*domain.ExchangeOrder{},
	}
}

func (f *fakeVenue) order(side domain.OrderSide, amount float64, clientID string, reduceOnly bool) (*domain.ExchangeOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := venueCall{clientID: clientID, reduceOnly: reduceOnly, side: side, amount: amount}
	f.calls = append(f.calls, c)

	if _, taken := f.held[clientID]; taken {
		return nil, fmt.Errorf("fake %s: %w", f.id, base.ErrDuplicateClientOrderID)
	}
	how := takes
	if f.script != nil {
		how = f.script(len(f.calls), c)
	}
	switch how {
	case loses:
		return nil, errTimeout
	case refuses:
		return nil, fmt.Errorf("fake %s: %w", f.id, base.ErrOrderRejected)
	}
	o := &domain.ExchangeOrder{
		ExchangeID:      f.id,
		ExchangeOrderID: fmt.Sprintf("%s-%d", f.id, len(f.held)+1),
		ClientOrderID:   clientID,
		Side:            side,
		Status:          "closed",
		RequestedQty:    dec(fmt.Sprint(amount)),
		FilledQty:       dec(fmt.Sprint(amount)),
		AveragePrice:    dec("50000"),
		Cost:            dec(fmt.Sprint(amount * 50000)),
		FeeCost:         dec("0.5"),
	}
	if how == partFills || how == rests {
		o.Status = map[callResult]string{partFills: "canceled", rests: "open"}[how]
		o.FilledQty = dec(fmt.Sprint(f.part))
		o.Cost = dec(fmt.Sprint(f.part * 50000))
	}
	f.held[clientID] = o
	f.byID[o.ExchangeOrderID] = o
	if how == takesThenFails {
		return nil, errTimeout
	}
	reply := *o
	return &reply, nil
}

func (f *fakeVenue) CreateMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	return f.order(side, amount, clientOrderID, false)
}

func (f *fakeVenue) CloseMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	return f.order(side, amount, clientOrderID, true)
}

func (f *fakeVenue) FetchOrder(_ context.Context, orderID, _ string) (*domain.ExchangeOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o, ok := f.byID[orderID]; ok {
		reply := *o
		return &reply, nil
	}
	return nil, fmt.Errorf("fake %s: order %s: %w", f.id, orderID, base.ErrOrderNotFound)
}

func (f *fakeVenue) FetchOrderByClientID(_ context.Context, clientOrderID, _ string) (*domain.ExchangeOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	if o, ok := f.held[clientOrderID]; ok && f.lookups > f.hideLookups {
		reply := *o
		return &reply, nil
	}
	return nil, fmt.Errorf("fake %s: %w", f.id, base.ErrOrderNotFound)
}

// has is how many orders the venue placed.
func (f *fakeVenue) has() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.held)
}

func (f *fakeVenue) callList() []venueCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]venueCall(nil), f.calls...)
}

func (f *fakeVenue) reduceOnlyCalls() int {
	n := 0
	for _, c := range f.callList() {
		if c.reduceOnly {
			n++
		}
	}
	return n
}

func (f *fakeVenue) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

var _ base.PrivateExchange = (*fakeVenue)(nil)

// ---------------------------------------------------------------------------

// ordersFixture is a trader between two fake venues: bybit holds the long leg,
// okx the short.
type ordersFixture struct {
	ps         *mockPositionStore
	tr         *Trader
	bybit, okx *fakeVenue
}

func newOrdersFixture() *ordersFixture {
	ps := newMockPositionStore()
	bybit, okx := newFakeVenue("bybit"), newFakeVenue("okx")
	return &ordersFixture{ps: ps, tr: newTestTrader(ps, bybit, okx), bybit: bybit, okx: okx}
}

// pendingOpen is a position to open: 0.01 BTC on each leg in one order.
func (f *ordersFixture) pendingOpen() *domain.Position {
	p := pendingPosition("pos-open", domain.SizeTypeQuantity, "0.01", "", 0)
	p.UserID = "test-user-id"
	f.ps.positions[p.ID] = p
	return p
}

// closing is a position held at 0.1 on each leg, asked to close.
func (f *ordersFixture) closing() *domain.Position {
	p := heldPosition(domain.PositionStatusClosing)
	p.LongFilledQty, p.ShortFilledQty = dec("0.1"), dec("0.1")
	f.ps.positions[p.ID] = p
	return p
}

func (f *ordersFixture) records(positionID string) []domain.ExchangeOrder {
	f.ps.mu.Lock()
	defer f.ps.mu.Unlock()
	var out []domain.ExchangeOrder
	for _, o := range f.ps.orders {
		if o.PositionID == positionID {
			out = append(out, o)
		}
	}
	return out
}

// record returns the record of the order of this leg, action and step.
func (f *ordersFixture) record(t *testing.T, positionID, leg, action string, step int) domain.ExchangeOrder {
	t.Helper()
	for _, o := range f.records(positionID) {
		if o.Leg == leg && o.Action == action && o.Step == step {
			return o
		}
	}
	t.Fatalf("no record of the %s %s order, step %d: %+v", leg, action, step, f.records(positionID))
	return domain.ExchangeOrder{}
}

func (f *ordersFixture) position(id string) domain.Position {
	f.ps.mu.Lock()
	defer f.ps.mu.Unlock()
	return *f.ps.positions[id]
}

// --- storing an order ------------------------------------------------------

func TestStoreOrderDerivesTheClientIDFromPositionLegActionAndStep(t *testing.T) {
	f := newOrdersFixture()
	ctx := context.Background()
	rec := func(leg, action string) *domain.ExchangeOrder {
		return &domain.ExchangeOrder{UserID: "test-user-id", PositionID: "pos-x", ExchangeID: "bybit", Leg: leg, Action: action, Status: "pending"}
	}

	first, second, other, close1 := rec("long", "open"), rec("long", "open"), rec("short", "open"), rec("long", "close")
	for _, o := range []*domain.ExchangeOrder{first, second, other, close1} {
		if err := f.tr.storeOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name string
		got  *domain.ExchangeOrder
		step int
	}{
		{"first open of the long leg", first, 1},
		{"second open of the long leg", second, 2},
		{"first open of the short leg", other, 1},
		{"first close of the long leg", close1, 1},
	} {
		if c.got.Step != c.step {
			t.Errorf("%s: step %d, want %d", c.name, c.got.Step, c.step)
		}
		if want := clientorder.ID("pos-x", c.got.Leg, c.got.Action, c.step); c.got.ClientOrderID != want {
			t.Errorf("%s: client order ID %q, want %q", c.name, c.got.ClientOrderID, want)
		}
	}
	if first.ClientOrderID == second.ClientOrderID {
		t.Error("two orders of one leg and action got the same client order ID")
	}
}

// --- sending an order ------------------------------------------------------

// The case of the issue: the venue accepts the order, then the call fails. The
// order is found by its client order ID, the position opens, and nothing is sent
// twice or rolled back.
func TestOpenWhereACallFailsAfterTheVenueAcceptedIt(t *testing.T) {
	f := newOrdersFixture()
	p := f.pendingOpen()
	f.bybit.script = func(int, venueCall) callResult { return takesThenFails }

	if err := f.tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	if got := f.position(p.ID); got.Status != domain.PositionStatusOpen || got.ErrorMessage != "" {
		t.Errorf("position is %s with %q, want open and no message", got.Status, got.ErrorMessage)
	}
	// One order on each venue, one call each, and no close of either.
	if f.bybit.has() != 1 || f.okx.has() != 1 {
		t.Errorf("orders placed: bybit %d, okx %d; want 1 each", f.bybit.has(), f.okx.has())
	}
	if n := len(f.bybit.callList()); n != 1 {
		t.Errorf("bybit received %d order calls, want 1: it must not be sent twice", n)
	}
	if f.bybit.reduceOnlyCalls()+f.okx.reduceOnlyCalls() != 0 {
		t.Error("a leg was rolled back though both orders exist")
	}
	if f.bybit.lookupCount() == 0 {
		t.Error("the failed call was not followed by a lookup by client order ID")
	}

	// The position holds what the venue filled.
	got := f.position(p.ID)
	if !got.LongFilledQty.Equal(dec("0.01")) || !got.ShortFilledQty.Equal(dec("0.01")) {
		t.Errorf("filled long %s short %s, want 0.01 each", got.LongFilledQty, got.ShortFilledQty)
	}

	// The records carry the IDs the orders were sent with, and the venue's IDs.
	long := f.record(t, p.ID, "long", "open", 1)
	if want := clientorder.ID(p.ID, "long", "open", 1); long.ClientOrderID != want || f.bybit.callList()[0].clientID != want {
		t.Errorf("long record has %q, the call carried %q, want %q", long.ClientOrderID, f.bybit.callList()[0].clientID, want)
	}
	if long.ExchangeOrderID != "bybit-1" || long.Status != "closed" || !long.FilledQty.Equal(dec("0.01")) {
		t.Errorf("long record: order %q, status %q, filled %s", long.ExchangeOrderID, long.Status, long.FilledQty)
	}
}

func TestOpenStoresTheClientIDBeforeAnythingIsSent(t *testing.T) {
	f := newOrdersFixture()
	p := f.pendingOpen()
	var mu sync.Mutex
	seen := map[string]string{}
	for _, v := range []*fakeVenue{f.bybit, f.okx} {
		v.script = func(_ int, c venueCall) callResult {
			// Called while the order is being sent: its record must be stored.
			for _, o := range f.records(p.ID) {
				if o.ClientOrderID == c.clientID {
					mu.Lock()
					seen[c.clientID] = o.Status
					mu.Unlock()
				}
			}
			return takes
		}
	}

	if err := f.tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, v := range []*fakeVenue{f.bybit, f.okx} {
		id := v.callList()[0].clientID
		if seen[id] != "pending" {
			t.Errorf("%s: the record of %s was %q when the order was sent, want pending", v.id, id, seen[id])
		}
	}
}

// A call that never got there is found out by the lookup, and the order is not
// placed: this leg fails, and the other, which was placed, is rolled back as it
// was before.
func TestOpenWhereACallNeverReachedTheVenue(t *testing.T) {
	f := newOrdersFixture()
	p := f.pendingOpen()
	f.bybit.script = func(int, venueCall) callResult { return loses }

	err := f.tr.executeOpen(context.Background(), p.UserID, p.ID)
	if err == nil {
		t.Fatal("executeOpen succeeded though a leg was never placed")
	}
	if isUnknown(err) {
		t.Errorf("the venue answered that it has no such order, but the error says unknown: %v", err)
	}

	if got := f.position(p.ID); got.Status != domain.PositionStatusFailed {
		t.Errorf("position is %s, want failed", got.Status)
	}
	if f.bybit.has() != 0 {
		t.Errorf("bybit placed %d orders, want 0", f.bybit.has())
	}
	if n := len(f.bybit.callList()); n != 1 {
		t.Errorf("bybit received %d order calls: an order that opens is not sent again", n)
	}
	// okx placed the short, and the rollback closed it: two calls, the second one
	// reduce-only.
	if calls := f.okx.callList(); len(calls) != 2 || calls[0].reduceOnly || !calls[1].reduceOnly {
		t.Errorf("okx calls %+v, want the open and then its rollback", calls)
	}
	if got := f.record(t, p.ID, "long", "open", 1); got.Status != "failed" {
		t.Errorf("the record of the order that never got there is %q, want failed", got.Status)
	}
	// The rollback is an order of its own, with an ID of its own.
	rollback := f.record(t, p.ID, "short", "close", 1)
	if rollback.ClientOrderID == f.record(t, p.ID, "short", "open", 1).ClientOrderID {
		t.Error("the rollback was sent with the client order ID of the order it undoes")
	}
}

func TestAVenueRefusalIsNotLookedUp(t *testing.T) {
	f := newOrdersFixture()
	p := f.pendingOpen()
	f.bybit.script = func(int, venueCall) callResult { return refuses }

	if err := f.tr.executeOpen(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("executeOpen succeeded though bybit refused the order")
	}
	if n := f.bybit.lookupCount(); n != 0 {
		t.Errorf("%d lookups after a refusal: the venue said no order exists", n)
	}
	if got := f.position(p.ID); got.Status != domain.PositionStatusFailed {
		t.Errorf("position is %s, want failed", got.Status)
	}
}

// When the venue cannot be asked, whether the order exists is not known, and
// nothing is decided on it: no rollback of the leg that was placed, no failure,
// no second order. The next start asks.
func TestOpenWhereTheOrderCannotBeLookedUp(t *testing.T) {
	f := newOrdersFixture()
	p := f.pendingOpen()
	f.bybit.script = func(int, venueCall) callResult { return takesThenFails }
	f.bybit.lookupErr = errors.New("lookup: connection refused")

	err := f.tr.executeOpen(context.Background(), p.UserID, p.ID)
	if !isUnknown(err) {
		t.Fatalf("err = %v, want one that says the result is unknown", err)
	}

	got := f.position(p.ID)
	if got.Status != domain.PositionStatusOpening {
		t.Errorf("position is %s, want it left opening", got.Status)
	}
	if !strings.Contains(got.ErrorMessage, "unknown") {
		t.Errorf("position says %q, want it to say the result is unknown", got.ErrorMessage)
	}
	if n := len(f.okx.callList()); n != 1 || f.okx.reduceOnlyCalls() != 0 {
		t.Errorf("okx received %d calls: the placed leg must not be rolled back around an order that may exist", n)
	}
	if n := len(f.bybit.callList()); n != 1 {
		t.Errorf("bybit received %d calls, want the one", n)
	}
	if got := f.record(t, p.ID, "long", "open", 1); got.Status != orderUnknown {
		t.Errorf("record is %q, want unknown", got.Status)
	}

	// The next start: the venue can be asked, and the record says what it has.
	f.bybit.lookupErr = nil
	if err := f.tr.resolveOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	long := f.record(t, p.ID, "long", "open", 1)
	if long.Status != "closed" || long.ExchangeOrderID != "bybit-1" || !long.FilledQty.Equal(dec("0.01")) {
		t.Errorf("after the start: status %q, order %q, filled %s; want the venue's order, filled", long.Status, long.ExchangeOrderID, long.FilledQty)
	}
}

func TestSteppedOpenWhereAStepFailsAfterTheVenueAcceptedIt(t *testing.T) {
	f := newOrdersFixture()
	p := pendingPosition("pos-steps", domain.SizeTypeQuantity, "0.02", "0.01", 2)
	p.UserID = "test-user-id"
	f.ps.positions[p.ID] = p
	// bybit's first call fails after it placed the order.
	f.bybit.script = func(n int, _ venueCall) callResult {
		if n == 1 {
			return takesThenFails
		}
		return takes
	}

	if err := f.tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	got := f.position(p.ID)
	if got.Status != domain.PositionStatusOpen || got.StepsCompleted != 2 {
		t.Errorf("position is %s after %d steps, want open after 2", got.Status, got.StepsCompleted)
	}
	if f.bybit.has() != 2 || f.okx.has() != 2 {
		t.Errorf("orders placed: bybit %d, okx %d; want 2 each", f.bybit.has(), f.okx.has())
	}
	if n := len(f.bybit.callList()); n != 2 {
		t.Errorf("bybit received %d order calls, want 2: step 1 must not be sent again", n)
	}
	// Each step has its own ID.
	for step := 1; step <= 2; step++ {
		want := clientorder.ID(p.ID, "long", "open", step)
		if got := f.record(t, p.ID, "long", "open", step); got.ClientOrderID != want {
			t.Errorf("step %d: client order ID %q, want %q", step, got.ClientOrderID, want)
		}
	}
	if !got.LongFilledQty.Equal(dec("0.02")) {
		t.Errorf("long filled %s, want 0.02", got.LongFilledQty)
	}
}

func TestSteppedOpenLeavesAStepWhoseResultIsUnknown(t *testing.T) {
	f := newOrdersFixture()
	p := pendingPosition("pos-steps", domain.SizeTypeQuantity, "0.02", "0.01", 2)
	p.UserID = "test-user-id"
	f.ps.positions[p.ID] = p
	f.bybit.script = func(n int, _ venueCall) callResult {
		if n == 2 {
			return takesThenFails
		}
		return takes
	}

	// Step 1 goes through; at step 2 the lookup is down.
	f.bybit.lookupErr = errors.New("lookup: connection refused")
	err := f.tr.executeOpen(context.Background(), p.UserID, p.ID)

	if !isUnknown(err) {
		t.Fatalf("err = %v, want unknown", err)
	}
	if got := f.position(p.ID); got.Status != domain.PositionStatusOpening {
		t.Errorf("position is %s, want opening", got.Status)
	}
	// Nothing was rolled back or sent again.
	if f.bybit.reduceOnlyCalls()+f.okx.reduceOnlyCalls() != 0 {
		t.Error("a leg was closed around an order that may exist")
	}
}

// --- closing ----------------------------------------------------------------

func TestCloseWhereACallFailsAfterTheVenueAcceptedIt(t *testing.T) {
	f := newOrdersFixture()
	p := f.closing()
	for _, v := range []*fakeVenue{f.bybit, f.okx} {
		v.script = func(int, venueCall) callResult { return takesThenFails }
	}

	if err := f.tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeClose: %v", err)
	}

	got := f.position(p.ID)
	if got.Status != domain.PositionStatusClosed {
		t.Errorf("position is %s, want closed", got.Status)
	}
	for _, v := range []*fakeVenue{f.bybit, f.okx} {
		if v.has() != 1 || len(v.callList()) != 1 {
			t.Errorf("%s: %d orders from %d calls, want one close sent once", v.id, v.has(), len(v.callList()))
		}
	}
	// The exit price comes from the order the lookup found.
	if !got.LongExitPrice.Equal(dec("50000")) || !got.ShortExitPrice.Equal(dec("50000")) {
		t.Errorf("exit prices long %s short %s, want 50000", got.LongExitPrice, got.ShortExitPrice)
	}
}

// A reduce-only order that never got there is sent once more, with the same ID.
func TestCloseThatNeverGotThereIsSentAgainWithTheSameID(t *testing.T) {
	f := newOrdersFixture()
	p := f.closing()
	f.bybit.script = func(n int, _ venueCall) callResult {
		if n == 1 {
			return loses
		}
		return takes
	}

	if err := f.tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeClose: %v", err)
	}

	calls := f.bybit.callList()
	if len(calls) != 2 || calls[0].clientID != calls[1].clientID {
		t.Errorf("bybit calls %+v, want two with the same client order ID", calls)
	}
	if f.bybit.has() != 1 {
		t.Errorf("bybit placed %d orders, want 1", f.bybit.has())
	}
	if got := f.position(p.ID); got.Status != domain.PositionStatusClosed {
		t.Errorf("position is %s, want closed", got.Status)
	}
}

// The venue lags: its lookups do not show the order it accepted, so the close is
// sent again, and the venue refuses it as a duplicate. The order is found, and
// there is still one.
func TestCloseSentAgainIsRefusedAsADuplicateAndTheOrderIsFound(t *testing.T) {
	f := newOrdersFixture()
	p := f.closing()
	f.bybit.script = func(n int, _ venueCall) callResult {
		if n == 1 {
			return takesThenFails
		}
		return takes
	}
	f.bybit.hideLookups = len(lookupDelays)

	if err := f.tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeClose: %v", err)
	}

	calls := f.bybit.callList()
	if len(calls) != 2 || calls[0].clientID != calls[1].clientID {
		t.Errorf("bybit calls %+v, want two with the same client order ID", calls)
	}
	if f.bybit.has() != 1 {
		t.Errorf("bybit placed %d orders, want 1: the duplicate must be refused", f.bybit.has())
	}
	if got := f.position(p.ID); got.Status != domain.PositionStatusClosed {
		t.Errorf("position is %s, want closed", got.Status)
	}
	if got := f.record(t, p.ID, "long", "close", 1); got.ExchangeOrderID != "bybit-1" {
		t.Errorf("the record has order %q, want the one the venue placed", got.ExchangeOrderID)
	}
}

func TestCloseWhereTheOrderCannotBeLookedUpStaysClosing(t *testing.T) {
	f := newOrdersFixture()
	p := f.closing()
	f.bybit.script = func(int, venueCall) callResult { return takesThenFails }
	f.bybit.lookupErr = errors.New("lookup: connection refused")

	err := f.tr.executeClose(context.Background(), p.UserID, p.ID)
	if !isUnknown(err) {
		t.Fatalf("err = %v, want unknown", err)
	}
	if got := f.position(p.ID); got.Status != domain.PositionStatusClosing {
		t.Errorf("position is %s, want it left closing", got.Status)
	}
	if n := len(f.bybit.callList()); n != 1 {
		t.Errorf("bybit received %d calls, want 1: nothing is sent again while the order may exist", n)
	}
}

// --- startup ----------------------------------------------------------------

func TestStartupResolvesOrdersLeftOpen(t *testing.T) {
	f := newOrdersFixture()
	p := f.closing()
	ctx := context.Background()
	stored := func(venue, leg, status string) *domain.ExchangeOrder {
		o := &domain.ExchangeOrder{
			UserID: p.UserID, PositionID: p.ID, ExchangeID: venue, Symbol: p.Symbol,
			Leg: leg, Action: "close", Status: status, ContractSize: dec("1"),
		}
		if err := f.tr.storeOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
		return o
	}

	// The long close was sent and the process stopped: the venue has it. The short
	// close was stored and never sent: the venue does not.
	sent := stored("bybit", "long", "submitted")
	f.bybit.mu.Lock()
	f.bybit.held[sent.ClientOrderID] = &domain.ExchangeOrder{
		ExchangeOrderID: "bybit-9", ClientOrderID: sent.ClientOrderID, Status: "closed",
		FilledQty: dec("0.1"), AveragePrice: dec("51000"), FeeCost: dec("0.3"),
	}
	f.bybit.mu.Unlock()
	neverSent := stored("okx", "short", orderPending)

	if err := f.tr.resolveOrders(ctx); err != nil {
		t.Fatal(err)
	}

	long := f.record(t, p.ID, "long", "close", sent.Step)
	if long.Status != "closed" || long.ExchangeOrderID != "bybit-9" || !long.AveragePrice.Equal(dec("51000")) || !long.FilledQty.Equal(dec("0.1")) {
		t.Errorf("sent order: status %q, order %q, price %s, filled %s; want what the venue has", long.Status, long.ExchangeOrderID, long.AveragePrice, long.FilledQty)
	}
	if got := f.record(t, p.ID, "short", "close", neverSent.Step); got.Status != orderFailed {
		t.Errorf("order that never reached the venue is %q, want failed", got.Status)
	}
	if n := len(f.okx.callList()) + len(f.bybit.callList()); n != 0 {
		t.Errorf("startup sent %d orders: it only asks", n)
	}
}

func TestStartupLeavesAnOrderItCannotAskAbout(t *testing.T) {
	f := newOrdersFixture()
	p := f.closing()
	ctx := context.Background()
	o := &domain.ExchangeOrder{UserID: p.UserID, PositionID: p.ID, ExchangeID: "bybit", Symbol: p.Symbol,
		Leg: "long", Action: "close", Status: orderUnknown}
	if err := f.tr.storeOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	f.bybit.lookupErr = errors.New("lookup: connection refused")

	if err := f.tr.resolveOrders(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.record(t, p.ID, "long", "close", 1); got.Status != orderUnknown {
		t.Errorf("record is %q, want it left unknown for the next start", got.Status)
	}
}

// A rollback and a reconcile order are orders too: each is stored, and sent with
// its own ID.
func TestRollbackOfAStuckOpeningIsAnOrderWithAClientID(t *testing.T) {
	f := newOrdersFixture()
	p := stuckOpening()
	f.ps.positions[p.ID] = p
	// Only the long leg is at its venue.
	f.bybit.fetchedPosition = &base.ExchangePosition{Contracts: dec("0.1"), EntryPrice: dec("50000"), Side: domain.PositionSideLong}

	if err := f.tr.recoverStuckOpening(context.Background()); err != nil {
		t.Fatal(err)
	}

	calls := f.bybit.callList()
	if len(calls) != 1 || !calls[0].reduceOnly {
		t.Fatalf("bybit calls %+v, want one reduce-only close", calls)
	}
	rec := f.record(t, p.ID, "long", "close", 1)
	if rec.ClientOrderID != calls[0].clientID || rec.ClientOrderID != clientorder.ID(p.ID, "long", "close", 1) {
		t.Errorf("record %q, call %q, want both clientorder.ID(...)", rec.ClientOrderID, calls[0].clientID)
	}
}
