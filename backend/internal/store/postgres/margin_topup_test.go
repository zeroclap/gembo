package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestMarginTopUps(t *testing.T) {
	ctx := context.Background()
	pg, p := ordersFixture(t)
	d := decimal.RequireFromString

	if got, err := pg.GetMarginTopUp(ctx, p.UserID, p.ID); err != nil || got != nil {
		t.Fatalf("before it is set = %+v, %v", got, err)
	}
	// Nothing is kept of a leg whose position never opted in.
	state := domain.MarginTopUpState{PositionID: p.ID, UserID: p.UserID, Leg: "long", Reason: domain.TopUpNoBalance}
	if err := pg.SaveMarginTopUpState(ctx, state, dealEventFor(p, domain.EventMarginBlocked)); err != nil {
		t.Fatalf("SaveMarginTopUpState: %v", err)
	}
	if states, err := pg.ListMarginTopUpStates(ctx, []string{p.ID}); err != nil || len(states) != 0 {
		t.Fatalf("states without an opt-in = %+v, %v", states, err)
	}

	m := &domain.MarginTopUp{PositionID: p.ID, UserID: p.UserID, TriggerPct: d("20"), TargetPct: d("35")}
	if err := pg.SetMarginTopUp(ctx, m); err != nil {
		t.Fatalf("SetMarginTopUp: %v", err)
	}
	first := m.SetAt
	m.TriggerPct = d("15")
	if err := pg.SetMarginTopUp(ctx, m); err != nil {
		t.Fatalf("change: %v", err)
	}
	got, err := pg.GetMarginTopUp(ctx, p.UserID, p.ID)
	if err != nil || got == nil || !got.TriggerPct.Equal(d("15")) || !got.TargetPct.Equal(d("35")) || got.SetAt.Before(first) {
		t.Fatalf("read back = %+v, %v", got, err)
	}
	// An opening position is not listed yet; an open one is.
	if list, err := pg.ListMarginTopUps(ctx); err != nil || len(list) != 0 {
		t.Fatalf("listed while opening = %+v, %v", list, err)
	}
	p.Status = domain.PositionStatusOpen
	if err := pg.UpdatePosition(ctx, p); err != nil {
		t.Fatalf("UpdatePosition: %v", err)
	}
	list, err := pg.ListMarginTopUps(ctx)
	if err != nil || len(list) != 1 || list[0].PositionID != p.ID || list[0].UserID != p.UserID {
		t.Fatalf("listed = %+v, %v", list, err)
	}
	// Levels that make no sense are refused by the database too.
	bad := &domain.MarginTopUp{PositionID: p.ID, UserID: p.UserID, TriggerPct: d("40"), TargetPct: d("35")}
	if err := pg.SetMarginTopUp(ctx, bad); err == nil {
		t.Fatal("a trigger over the target was stored")
	}

	since := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	state.Since, state.Told = &since, []domain.TopUpBlock{domain.TopUpNoBalance}
	if err := pg.SaveMarginTopUpState(ctx, state, dealEventFor(p, domain.EventMarginBlocked)); err != nil {
		t.Fatalf("SaveMarginTopUpState: %v", err)
	}
	states, err := pg.ListMarginTopUpStates(ctx, []string{p.ID})
	if err != nil || len(states) != 1 || states[0].Reason != domain.TopUpNoBalance || len(states[0].Told) != 1 ||
		states[0].Since == nil || !states[0].Since.Equal(since) || states[0].ClearSince != nil {
		t.Fatalf("states = %+v, %v", states, err)
	}

	// Only automatic transfers that did not fail count against the caps.
	add := func(leg, amount string, source domain.MarginSource, state domain.MarginTransferState) {
		t.Helper()
		tr := &domain.MarginTransfer{UserID: p.UserID, PositionID: p.ID, Leg: leg, ExchangeID: "gate",
			CredentialID: p.LongCredentialID, Coin: "USDT", Amount: d(amount), Source: source}
		if err := pg.CreateMarginTransfer(ctx, tr); err != nil {
			t.Fatalf("CreateMarginTransfer: %v", err)
		}
		tr.State = state
		now := time.Now().UTC()
		tr.FinishedAt = &now
		if done, err := pg.FinishMarginTransfer(ctx, tr); err != nil || !done {
			t.Fatalf("FinishMarginTransfer = %v, %v", done, err)
		}
	}
	add("long", "1", domain.MarginByAutoTopUp, domain.MarginTransferDone)
	add("long", "2", domain.MarginByAutoTopUp, domain.MarginTransferUnknown)
	add("long", "4", domain.MarginByAutoTopUp, domain.MarginTransferFailed)
	add("long", "8", domain.MarginByOperator, domain.MarginTransferDone)
	add("short", "16", domain.MarginByAutoTopUp, domain.MarginTransferDone)
	ofLeg, ofAccount, err := pg.AutoMarginSince(ctx, p.ID, "long", p.LongCredentialID, time.Now().Add(-time.Hour))
	if err != nil || !ofLeg.Equal(d("3")) || !ofAccount.Equal(d("19")) {
		t.Errorf("since an hour ago = leg %s, account %s, %v, want 3 and 19", ofLeg, ofAccount, err)
	}
	ofLeg, ofAccount, err = pg.AutoMarginSince(ctx, p.ID, "long", p.LongCredentialID, time.Now().Add(time.Hour))
	if err != nil || !ofLeg.IsZero() || !ofAccount.IsZero() {
		t.Errorf("since later = %s, %s, %v", ofLeg, ofAccount, err)
	}
	rows, err := pg.ListMarginTransfers(ctx, p.UserID, p.ID)
	if err != nil || len(rows) != 5 {
		t.Fatalf("transfers = %d, %v", len(rows), err)
	}
	bySource := map[domain.MarginSource]int{}
	for _, r := range rows {
		bySource[r.Source]++
	}
	if bySource[domain.MarginByAutoTopUp] != 4 || bySource[domain.MarginByOperator] != 1 {
		t.Errorf("sources = %v", bySource)
	}

	if ok, err := pg.DeleteMarginTopUp(ctx, p.UserID, p.ID); err != nil || !ok {
		t.Fatalf("DeleteMarginTopUp = %v, %v", ok, err)
	}
	if ok, err := pg.DeleteMarginTopUp(ctx, p.UserID, p.ID); err != nil || ok {
		t.Errorf("delete again = %v, %v", ok, err)
	}
	if states, err := pg.ListMarginTopUpStates(ctx, []string{p.ID}); err != nil || len(states) != 0 {
		t.Errorf("states after it was switched off = %+v, %v", states, err)
	}
}
