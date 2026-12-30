package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #362.

func testTerms() (*domain.EntryTerms, *domain.ExitTerms) {
	rules := func(op domain.RuleOp, limit int64) []domain.Rule {
		return []domain.Rule{{Conditions: []domain.Condition{
			{Figure: domain.FigureSpread, Op: op, Limit: decimal.NewFromInt(limit)}}}}
	}
	return &domain.EntryTerms{Rules: rules(domain.OpAbove, 1), ChunkSize: decimal.NewFromInt(100),
			ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)},
		&domain.ExitTerms{Rules: rules(domain.OpBelow, 0), MaxHoldMs: 1000, AtMaxHold: domain.AtMaxHoldClose}
}

// armedWithRules is an armed deal of the trade of p with its work order.
func armedWithRules(t *testing.T, ps *pgstore.Store, p *domain.Position, exit bool) (*domain.Deal, *domain.WorkOrder) {
	t.Helper()
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	entryTerms, exitTerms := testTerms()
	if !exit {
		exitTerms = nil
	}
	actor := domain.Actor{Kind: domain.ActorOperator, UserID: p.UserID}
	key := domain.OpportunityKey(p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	d := &domain.Deal{
		UserID: p.UserID, OpportunityKey: key, Strategy: p.ArbitrageType, Origin: domain.DealOriginOperator,
		CreatedBy: actor, OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Key: key, Absent: domain.OfferGone},
		Request: json.RawMessage(`{"symbol":"` + p.Symbol + `"}`), ExpiresAt: &expires,
	}
	w := &domain.WorkOrder{Phase: domain.WorkEntry, State: domain.WorkWaiting, Entry: entryTerms, Exit: exitTerms,
		CreatedBy: actor}
	stored, err := ps.CreateArmedWorkDeal(context.Background(), d, w, domain.DealEvent{
		Kind: domain.EventArmed, At: time.Now().UTC(), Actor: actor, V: domain.DealEventVersion,
		Payload: json.RawMessage(`{}`),
	}, 10)
	if err != nil || !stored {
		t.Fatalf("stored %v, %v", stored, err)
	}
	return d, w
}

func enterWith(t *testing.T, ps *pgstore.Store, p *domain.Position, d *domain.Deal, w *domain.WorkOrder) (*domain.Position, bool) {
	t.Helper()
	next, triggered := entry(p, d, time.Now().UTC())
	next.Status = domain.PositionStatusPending
	claimed, err := ps.EnterWorkOrder(context.Background(), d, next, w.ID, triggered)
	if err != nil {
		t.Fatal(err)
	}
	return next, claimed
}

func orderByID(t *testing.T, ps *pgstore.Store, userID, id string) *domain.WorkOrder {
	t.Helper()
	w, err := ps.GetWorkOrder(context.Background(), userID, id)
	if err != nil || w == nil {
		t.Fatalf("work order %s: %v, %v", id, w, err)
	}
	return w
}

func setStatus(t *testing.T, ps *pgstore.Store, p *domain.Position, status domain.PositionStatus, reason domain.CloseReason) {
	t.Helper()
	p.Status, p.CloseReason = status, reason
	if err := ps.UpdatePosition(context.Background(), p, dealEventFor(p, domain.EventCloseRequested)); err != nil {
		t.Fatal(err)
	}
}

func TestAWorkOrderEntersWithItsDeal(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, true)

	got := orderByID(t, ps, p.UserID, w.ID)
	if got.DealID != d.ID || got.State != domain.WorkWaiting || got.Phase != domain.WorkEntry || got.PositionID != "" ||
		got.Entry == nil || got.Exit == nil || got.Entry.Rules[0].String() != "spread > 1" ||
		got.Symbol != p.Symbol || got.Strategy != p.ArbitrageType {
		t.Fatalf("read back %+v", got)
	}
	// The armed evaluator is not given a deal with rules.
	armed, err := ps.ListArmedDeals(ctx)
	if err != nil || len(armed) != 0 {
		t.Errorf("armed deals %v %v", armed, err)
	}
	next, claimed := enterWith(t, ps, p, d, w)
	if !claimed {
		t.Fatal("not claimed")
	}
	got = orderByID(t, ps, p.UserID, w.ID)
	if got.State != domain.WorkSending || got.Chunks != 1 || got.PositionID != next.ID {
		t.Errorf("after the claim %+v", got)
	}
	if rec, err := ps.ReadDeal(ctx, p.UserID, d.ID); err != nil || len(rec.WorkOrders) != 1 || rec.WorkOrders[0].ID != w.ID {
		t.Errorf("the deal's record has no order: %v", err)
	}
}

func TestAWorkOrderThatIsNotWaitingIsNotEntered(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, false)
	if _, err := ps.ChangeWorkOrder(ctx, w.ID, func(w *domain.WorkOrder) ([]domain.DealEvent, error) {
		w.State, w.EndReason = domain.WorkEnded, domain.WorkCancelled
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, claimed := enterWith(t, ps, p, d, w); claimed {
		t.Fatal("an ended order was entered")
	}
	if got := dealOf(t, ps, p.UserID, d.ID); got.State != domain.DealStateArmed || got.PositionID != "" {
		t.Errorf("the deal was taken: %+v", got)
	}
}

func TestCancellingADealEndsItsWorkOrder(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, true)
	done, err := ps.CancelDeal(ctx, p.UserID, d.ID, domain.DealEvent{
		Kind: domain.EventCancelled, At: time.Now().UTC(), V: domain.DealEventVersion,
		Actor: domain.Actor{Kind: domain.ActorOperator}, Payload: json.RawMessage(`{}`),
	})
	if err != nil || !done {
		t.Fatalf("cancel: %v %v", done, err)
	}
	got := orderByID(t, ps, p.UserID, w.ID)
	if got.State != domain.WorkEnded || got.EndReason != domain.WorkCancelled || got.EndedAt == nil {
		t.Errorf("%+v", got)
	}
}

// Whatever closes a position ends its entry in the same write, and keeps the
// exit rules until the position is closed.
func TestClosingAPositionEndsItsWorkOrder(t *testing.T) {
	for _, withExit := range []bool{false, true} {
		ps, p := ordersFixture(t)
		ctx := context.Background()
		d, w := armedWithRules(t, ps, p, withExit)
		next, _ := enterWith(t, ps, p, d, w)

		setStatus(t, ps, next, domain.PositionStatusClosing, domain.CloseReasonStopLoss)
		got := orderByID(t, ps, p.UserID, w.ID)
		if got.EntryEndReason != string(domain.CloseReasonStopLoss) {
			t.Errorf("exit %v: entry ended %q", withExit, got.EntryEndReason)
		}
		if !withExit {
			if got.State != domain.WorkEnded || got.EndReason != string(domain.CloseReasonStopLoss) || got.EndedAt == nil {
				t.Errorf("without exit rules: %+v", got)
			}
			continue
		}
		if got.State != domain.WorkWaiting || got.Phase != domain.WorkExit || got.EndReason != "" || got.EndedAt != nil {
			t.Errorf("closing with exit rules: %+v", got)
		}
		// The close does not complete: the position is held again, and the exit
		// rules are still there.
		setStatus(t, ps, next, domain.PositionStatusOpen, "")
		if got := orderByID(t, ps, p.UserID, w.ID); got.State != domain.WorkWaiting || got.Phase != domain.WorkExit {
			t.Errorf("after a failed close: %+v", got)
		}
		setStatus(t, ps, next, domain.PositionStatusClosing, domain.CloseReasonNormal)
		setStatus(t, ps, next, domain.PositionStatusClosed, domain.CloseReasonNormal)
		if got := orderByID(t, ps, p.UserID, w.ID); got.State != domain.WorkEnded || got.EndReason != string(domain.CloseReasonNormal) {
			t.Errorf("closed: %+v", got)
		}
		if list, err := ps.ListActiveWorkOrders(ctx); err != nil || len(list) != 0 {
			t.Errorf("active: %v %v", list, err)
		}
	}
}

func TestAHeldPositionTakesOneExitOrder(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, false)
	next, _ := enterWith(t, ps, p, d, w)
	setStatus(t, ps, next, domain.PositionStatusOpen, "")

	_, exit := testTerms()
	order := func() *domain.WorkOrder {
		return &domain.WorkOrder{UserID: p.UserID, PositionID: next.ID, Phase: domain.WorkExit,
			State: domain.WorkWaiting, Exit: exit, CreatedBy: domain.Actor{Kind: domain.ActorOperator}}
	}
	// The entry order has not ended.
	if _, err := ps.CreateWorkOrder(ctx, order()); !errors.Is(err, store.ErrWorkOrderExists) {
		t.Fatalf("a second order: %v", err)
	}
	if _, err := ps.ChangeWorkOrder(ctx, w.ID, func(w *domain.WorkOrder) ([]domain.DealEvent, error) {
		w.State, w.EndReason = domain.WorkEnded, domain.WorkComplete
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	o := order()
	ok, err := ps.CreateWorkOrder(ctx, o)
	if err != nil || !ok || o.DealID != d.ID {
		t.Fatalf("create: %v %v %+v", ok, err, o)
	}
	other := order()
	other.PositionID = "00000000-0000-0000-0000-000000000000"
	if ok, err := ps.CreateWorkOrder(ctx, other); ok || err != nil {
		t.Errorf("of no position: %v %v", ok, err)
	}
}

func TestAChunksFillsAreCountedWithItsPosition(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, false)
	next, _ := enterWith(t, ps, p, d, w)
	order := &domain.ExchangeOrder{UserID: p.UserID, PositionID: next.ID, ExchangeID: p.LongExchangeID, Symbol: p.Symbol,
		Side: domain.OrderSideBuy, Leg: "long", Action: "open", Status: "closed", Unapplied: true,
		WorkOrderID: w.ID, WorkChunk: 1, ClientOrderID: "wo-1", Step: 1}
	if err := ps.CreateOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	listed, err := ps.ListOrdersByPosition(ctx, p.UserID, next.ID)
	if err != nil || len(listed) != 1 || listed[0].WorkOrderID != w.ID || listed[0].WorkChunk != 1 {
		t.Fatalf("orders %+v %v", listed, err)
	}

	next.Status, next.LongFilledQty = domain.PositionStatusOpen, decimal.NewFromInt(2)
	got, err := ps.ApplyWorkFills(ctx, p.UserID, next, []string{order.ID}, w.ID,
		func(w *domain.WorkOrder) ([]domain.DealEvent, error) {
			w.State = domain.WorkWaiting
			w.Progress.EntryDone = w.Progress.EntryDone.Add(decimal.NewFromInt(100))
			return []domain.DealEvent{{Kind: domain.EventOpened, At: time.Now().UTC(), V: 1,
				Actor: domain.Actor{Kind: domain.ActorStrategy}}}, nil
		}, dealEventFor(next, domain.EventSizeChanged))
	if err != nil || got == nil || got.State != domain.WorkWaiting || !got.Progress.EntryDone.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("%+v %v", got, err)
	}
	if list, err := ps.ListUnappliedOrders(ctx); err != nil || len(list) != 0 {
		t.Errorf("unapplied: %v %v", list, err)
	}
	stored, err := ps.GetPosition(ctx, p.UserID, next.ID)
	if err != nil || !stored.LongFilledQty.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("position %v %v", stored, err)
	}
	kinds := dealKinds(t, ps, d)
	want := []domain.DealEventKind{domain.EventArmed, domain.EventTriggered, domain.EventSizeChanged, domain.EventOpened}
	if len(kinds) != len(want) {
		t.Errorf("events %v, want %v", kinds, want)
	}

	// A change that asks for nothing writes nothing.
	before := got.UpdatedAt
	got, err = ps.ChangeWorkOrder(ctx, w.ID, func(w *domain.WorkOrder) ([]domain.DealEvent, error) {
		w.State = domain.WorkEnded
		return nil, store.ErrNoChange
	})
	if !errors.Is(err, store.ErrNoChange) || got.State != domain.WorkWaiting || !orderByID(t, ps, p.UserID, w.ID).UpdatedAt.Equal(before) {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := ps.ChangeWorkOrder(ctx, "00000000-0000-0000-0000-000000000000",
		func(*domain.WorkOrder) ([]domain.DealEvent, error) { return nil, nil }); got != nil || err != nil {
		t.Errorf("no order: %v %v", got, err)
	}
}

// A close that is asked for while a chunk's fill is being written stands, and
// the fill is not lost (issue #362).
func TestAFillKeepsACloseAskedForMeanwhile(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	d, w := armedWithRules(t, ps, p, false)
	next, _ := enterWith(t, ps, p, d, w)
	next.Status = domain.PositionStatusOpen
	if err := ps.UpdatePosition(ctx, next); err != nil {
		t.Fatal(err)
	}

	read, err := ps.GetPosition(ctx, p.UserID, next.ID)
	if err != nil {
		t.Fatal(err)
	}
	asked, err := ps.ChangePosition(ctx, p.UserID, next.ID, func(row *domain.Position) ([]domain.DealEvent, error) {
		row.Status = domain.PositionStatusClosing
		return []domain.DealEvent{dealEventFor(row, domain.EventCloseRequested)}, nil
	})
	if err != nil || asked == nil || asked.Status != domain.PositionStatusClosing {
		t.Fatalf("mark closing: %v, %v", asked, err)
	}
	read.LongFilledQty = decimal.NewFromInt(3)
	if err := ps.ApplyFills(ctx, p.UserID, read, nil); err != nil {
		t.Fatal(err)
	}
	got, err := ps.GetPosition(ctx, p.UserID, next.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.PositionStatusClosing || !got.LongFilledQty.Equal(decimal.NewFromInt(3)) {
		t.Errorf("status %s, long filled %s; want closing and 3", got.Status, got.LongFilledQty)
	}

	// ErrNoChange writes nothing and returns the position as it is.
	row, err := ps.ChangePosition(ctx, p.UserID, next.ID, func(*domain.Position) ([]domain.DealEvent, error) {
		return nil, store.ErrNoChange
	})
	if !errors.Is(err, store.ErrNoChange) || row == nil || row.Status != domain.PositionStatusClosing {
		t.Errorf("no change: %v, %v", row, err)
	}
	if row, err := ps.ChangePosition(ctx, p.UserID, "00000000-0000-0000-0000-000000000000",
		func(*domain.Position) ([]domain.DealEvent, error) { return nil, nil }); row != nil || err != nil {
		t.Errorf("no such position: %v, %v", row, err)
	}
}
