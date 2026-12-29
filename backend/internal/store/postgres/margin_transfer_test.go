package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #352.

func TestAMarginTransferIsStoredClaimedAndEndedOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	ask := func(leg string) (domain.MarginTransfer, error) {
		m := domain.MarginTransfer{
			UserID: p.UserID, PositionID: p.ID, Leg: leg, ExchangeID: "bybit", CredentialID: p.LongCredentialID,
			Coin: "USDT", Amount: decimal.RequireFromString("12.5"),
		}
		err := ps.CreateMarginTransfer(ctx, &m)
		return m, err
	}

	m, err := ask("long")
	if err != nil || m.ID == "" || m.State != domain.MarginTransferRequested || m.RequestedAt.IsZero() {
		t.Fatalf("created %+v: %v", m, err)
	}
	if _, err := ask("long"); !errors.Is(err, store.ErrMarginTransferInFlight) {
		t.Errorf("a second on the leg: %v", err)
	}
	if _, err := ask("short"); err != nil {
		t.Errorf("one on the other leg: %v", err)
	}
	if left, err := ps.ListMarginTransfersInFlight(ctx); err != nil || len(left) != 2 {
		t.Errorf("in flight: %v, %v", left, err)
	}

	sentAt := time.Now().UTC().Truncate(time.Microsecond)
	m.SentAt, m.Before = &sentAt, &domain.MarginFigures{Contracts: decimal.RequireFromString("3"), ReadAt: sentAt}
	if ok, err := ps.StartMarginTransfer(ctx, &m); !ok || err != nil {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	if ok, err := ps.StartMarginTransfer(ctx, &m); ok || err != nil {
		t.Errorf("a second claim: %v, %v", ok, err)
	}

	// A close asked for meanwhile: ending the transfer must not undo it.
	p.Status = domain.PositionStatusClosing
	if err := ps.UpdatePosition(ctx, p); err != nil {
		t.Fatal(err)
	}
	m.State, m.Error, m.FinishedAt = domain.MarginTransferUnknown, "no reply", &sentAt
	if ok, err := ps.FinishMarginTransfer(ctx, &m, dealEventFor(p, domain.EventMarginUnknown)); !ok || err != nil {
		t.Fatalf("finish: %v, %v", ok, err)
	}
	got := positionNow(t, ps, p)
	if got.Status != domain.PositionStatusClosing ||
		got.ErrorMessage != "margin transfer of 12.5 on the long leg unknown: no reply" {
		t.Errorf("position %s says %q", got.Status, got.ErrorMessage)
	}
	read, err := ps.GetMarginTransfer(ctx, p.UserID, m.ID)
	if err != nil || read == nil || read.State != domain.MarginTransferUnknown || read.Error != "no reply" ||
		read.Before == nil || !read.Before.Contracts.Equal(decimal.RequireFromString("3")) || read.After != nil ||
		read.SentAt == nil || !read.SentAt.Equal(sentAt) || !read.Amount.Equal(decimal.RequireFromString("12.5")) {
		t.Errorf("read %+v: %v", read, err)
	}
	// What ended is not ended again.
	m.State = domain.MarginTransferDone
	if ok, err := ps.FinishMarginTransfer(ctx, &m); ok || err != nil {
		t.Errorf("a second end: %v, %v", ok, err)
	}
	if other, err := ps.GetMarginTransfer(ctx, "00000000-0000-0000-0000-000000000000", m.ID); err != nil || other != nil {
		t.Errorf("another user's read %v, %v", other, err)
	}

	// A transfer that is made takes the leg's note away, and no other one.
	next, err := ask("long")
	if err != nil {
		t.Fatal(err)
	}
	next.State, next.FinishedAt = domain.MarginTransferDone, &sentAt
	if ok, err := ps.FinishMarginTransfer(ctx, &next); !ok || err != nil {
		t.Fatalf("finish: %v, %v", ok, err)
	}
	if got := positionNow(t, ps, p); got.ErrorMessage != "" {
		t.Errorf("the note stayed: %q", got.ErrorMessage)
	}
	p.ErrorMessage = "close failed: something else"
	if err := ps.UpdatePosition(ctx, p); err != nil {
		t.Fatal(err)
	}
	last, err := ask("long")
	if err != nil {
		t.Fatal(err)
	}
	last.State, last.FinishedAt = domain.MarginTransferDone, &sentAt
	if _, err := ps.FinishMarginTransfer(ctx, &last); err != nil {
		t.Fatal(err)
	}
	if got := positionNow(t, ps, p); got.ErrorMessage != "close failed: something else" {
		t.Errorf("another note was taken away: %q", got.ErrorMessage)
	}

	list, err := ps.ListMarginTransfers(ctx, p.UserID, p.ID)
	if err != nil || len(list) != 4 || list[0].ID != last.ID {
		t.Errorf("list %v: %v", list, err)
	}
}
