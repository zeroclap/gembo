package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestLiquidationLevelsAreKeptForEachUser(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)

	if got, err := ps.GetLiquidationLevels(ctx, p.UserID); err != nil || got != nil {
		t.Fatalf("levels %v, %v, want none", got, err)
	}
	mine := domain.LiquidationLevels{WarnPct: decimal.RequireFromString("22.5"), UrgentPct: decimal.NewFromInt(9)}
	if err := ps.SetLiquidationLevels(ctx, p.UserID, domain.DefaultLiquidationLevels()); err != nil {
		t.Fatal(err)
	}
	if err := ps.SetLiquidationLevels(ctx, p.UserID, mine); err != nil {
		t.Fatal(err)
	}
	got, err := ps.GetLiquidationLevels(ctx, p.UserID)
	if err != nil || got == nil || !got.WarnPct.Equal(mine.WarnPct) || !got.UrgentPct.Equal(mine.UrgentPct) {
		t.Fatalf("levels %v, %v", got, err)
	}
	all, err := ps.ListLiquidationLevels(ctx, []string{p.UserID, other})
	if err != nil || len(all) != 1 || !all[p.UserID].WarnPct.Equal(mine.WarnPct) {
		t.Errorf("levels of users %v, %v", all, err)
	}
	// The database refuses what could never work.
	bad := domain.LiquidationLevels{WarnPct: decimal.NewFromInt(5), UrgentPct: decimal.NewFromInt(10)}
	if err := ps.SetLiquidationLevels(ctx, p.UserID, bad); err == nil {
		t.Error("urgent over warn was stored")
	}
}

func TestALegWatchIsStoredWithWhatItTells(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC)

	if got, err := ps.ListLegWatches(ctx, []string{p.ID}); err != nil || len(got) != 0 {
		t.Fatalf("watches %v, %v", got, err)
	}
	w := domain.LegWatch{PositionID: p.ID, UserID: p.UserID, Leg: "long", Level: 2, Episode: 1, UnknownSince: &at}
	n := domain.Notification{
		UserID: p.UserID, Topic: domain.TopicPositionLiquidationNear, Severity: domain.SeverityCritical,
		Title: "near", DedupeKey: "liq:1", PositionID: p.ID, Data: []byte(`{}`), OccurredAt: at,
	}
	if err := ps.SaveLegWatch(ctx, w, n); err != nil {
		t.Fatal(err)
	}
	// The same again stores one notification and replaces the watch.
	w.Level, w.ClearSince, w.UnknownSince = 3, &at, nil
	if err := ps.SaveLegWatch(ctx, w, n); err != nil {
		t.Fatal(err)
	}
	got, err := ps.ListLegWatches(ctx, []string{p.ID})
	if err != nil || len(got) != 1 {
		t.Fatalf("watches %v, %v", got, err)
	}
	if g := got[0]; g.Level != 3 || g.Episode != 1 || g.ClearSince == nil || !g.ClearSince.Equal(at) ||
		g.UnknownSince != nil || g.UserID != p.UserID || g.Leg != "long" {
		t.Errorf("watch %+v", g)
	}
	inboxPass(t, ps)
	if got := inbox(t, ps, p.UserID); len(got) != 1 || got[0].Topic != domain.TopicPositionLiquidationNear {
		t.Errorf("inbox %+v", got)
	}

	// A notification that cannot be stored keeps the watch as it was.
	w.Level = 1
	broken := n
	broken.DedupeKey, broken.Severity = "liq:2", "deadly"
	if err := ps.SaveLegWatch(ctx, w, broken); err == nil {
		t.Fatal("stored a notification of no severity")
	}
	if got, err := ps.ListLegWatches(ctx, []string{p.ID}); err != nil || got[0].Level != 3 {
		t.Errorf("watch %+v, %v after a failed save", got, err)
	}
}
