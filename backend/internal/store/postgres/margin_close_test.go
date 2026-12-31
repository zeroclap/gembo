package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestMarginCloses(t *testing.T) {
	ctx := context.Background()
	pg, p := ordersFixture(t)
	d := decimal.RequireFromString

	if got, err := pg.GetMarginClose(ctx, p.UserID, p.ID); err != nil || got != nil {
		t.Fatalf("before it is set = %+v, %v", got, err)
	}
	// Nothing is kept of a leg whose position never opted in.
	state := domain.MarginCloseState{PositionID: p.ID, UserID: p.UserID, Leg: "long", Reason: domain.CloseBlockUnreadable}
	if err := pg.SaveMarginCloseState(ctx, state, dealEventFor(p, domain.EventMarginCloseBlocked)); err != nil {
		t.Fatalf("SaveMarginCloseState: %v", err)
	}
	if states, err := pg.ListMarginCloseStates(ctx, []string{p.ID}); err != nil || len(states) != 0 {
		t.Fatalf("states without an opt-in = %+v, %v", states, err)
	}

	m := &domain.MarginClose{PositionID: p.ID, UserID: p.UserID, ClosePct: d("8")}
	if err := pg.SetMarginClose(ctx, m); err != nil {
		t.Fatalf("SetMarginClose: %v", err)
	}
	// An opening position is not listed yet; an open one is.
	if list, err := pg.ListMarginCloses(ctx); err != nil || len(list) != 0 {
		t.Fatalf("listed while opening = %+v, %v", list, err)
	}
	p.Status = domain.PositionStatusOpen
	if err := pg.UpdatePosition(ctx, p); err != nil {
		t.Fatalf("UpdatePosition: %v", err)
	}
	list, err := pg.ListMarginCloses(ctx)
	if err != nil || len(list) != 1 || list[0].PositionID != p.ID || list[0].UserID != p.UserID ||
		!list[0].ClosePct.Equal(d("8")) {
		t.Fatalf("listed = %+v, %v", list, err)
	}

	since := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	state.Since, state.Told = &since, []domain.CloseBlock{domain.CloseBlockUnreadable}
	if err := pg.SaveMarginCloseState(ctx, state, dealEventFor(p, domain.EventMarginCloseBlocked)); err != nil {
		t.Fatalf("SaveMarginCloseState: %v", err)
	}
	states, err := pg.ListMarginCloseStates(ctx, []string{p.ID})
	if err != nil || len(states) != 1 || states[0].Reason != domain.CloseBlockUnreadable || len(states[0].Told) != 1 ||
		states[0].Since == nil || !states[0].Since.Equal(since) || states[0].ClearSince != nil {
		t.Fatalf("states = %+v, %v", states, err)
	}

	// A change of the level forgets what was told under the old one.
	first := m.SetAt
	m.ClosePct = d("12")
	if err := pg.SetMarginClose(ctx, m); err != nil {
		t.Fatalf("change: %v", err)
	}
	got, err := pg.GetMarginClose(ctx, p.UserID, p.ID)
	if err != nil || got == nil || !got.ClosePct.Equal(d("12")) || got.SetAt.Before(first) {
		t.Fatalf("read back = %+v, %v", got, err)
	}
	if states, err := pg.ListMarginCloseStates(ctx, []string{p.ID}); err != nil || len(states) != 0 {
		t.Fatalf("states after a change = %+v, %v", states, err)
	}
	// A level that makes no sense is refused by the database too.
	bad := &domain.MarginClose{PositionID: p.ID, UserID: p.UserID, ClosePct: d("95")}
	if err := pg.SetMarginClose(ctx, bad); err == nil {
		t.Fatal("a level over 90 was stored")
	}
	// Another user's opt-in is neither read nor changed.
	other := &domain.MarginClose{PositionID: p.ID, UserID: "00000000-0000-0000-0000-000000000001", ClosePct: d("50")}
	if err := pg.SetMarginClose(ctx, other); err == nil {
		t.Fatal("another user changed the opt-in")
	}
	if ok, err := pg.DeleteMarginClose(ctx, other.UserID, p.ID); err != nil || ok {
		t.Fatalf("another user's delete = %v, %v", ok, err)
	}

	state.Since = &since
	if err := pg.SaveMarginCloseState(ctx, state); err != nil {
		t.Fatalf("SaveMarginCloseState: %v", err)
	}
	if ok, err := pg.DeleteMarginClose(ctx, p.UserID, p.ID); err != nil || !ok {
		t.Fatalf("DeleteMarginClose = %v, %v", ok, err)
	}
	if ok, err := pg.DeleteMarginClose(ctx, p.UserID, p.ID); err != nil || ok {
		t.Errorf("delete again = %v, %v", ok, err)
	}
	if states, err := pg.ListMarginCloseStates(ctx, []string{p.ID}); err != nil || len(states) != 0 {
		t.Errorf("states after it was switched off = %+v, %v", states, err)
	}
}
