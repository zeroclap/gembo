package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestOrderGuardStateSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	url := startuptest.Database(t)
	open := func() *pgstore.Store {
		t.Helper()
		ps, err := pgstore.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.RunMigrations(); err != nil {
			t.Fatal(err)
		}
		return ps
	}

	ps := open()
	if ks, err := ps.KillSwitch(ctx); err != nil || ks.Halted {
		t.Fatalf("new database: kill switch %+v, error %v; want off", ks, err)
	}
	if settings, at, err := ps.OrderGuardSettings(ctx); err != nil || settings != nil || !at.IsZero() {
		t.Fatalf("new database: settings %s at %v, error %v; want none", settings, at, err)
	}

	halt := func(message string) {
		t.Helper()
		if _, _, err := ps.StartHalt(ctx, domain.NewHalt{Kind: domain.HaltIncident, Source: domain.HaltByStaff, Message: message}, ""); err != nil {
			t.Fatal(err)
		}
	}
	halt("first")
	first, err := ps.KillSwitch(ctx)
	if err != nil || !first.Halted || first.Since.IsZero() {
		t.Fatalf("after halt: %+v, error %v", first, err)
	}
	halt("second") // halting while halted changes nothing

	day := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	for _, r := range []struct {
		pnl string
		at  time.Time
	}{
		{"-100", day.Add(-time.Second)}, // the day before
		{"-7.5", day},
		{"2.25", day.Add(time.Hour)},
	} {
		if err := ps.AddRealizedPnL(ctx, domain.RealizedPnL{
			PositionID: "p1", ExchangeID: "bybit", Leg: "long", PnL: decimal.RequireFromString(r.pnl), At: r.at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ps.SaveOrderGuardSettings(ctx, json.RawMessage(`{"mode":"dry_run"}`)); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = open()
	defer ps.Close()
	ks, err := ps.KillSwitch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ks.Halted || ks.Reason != "first" || !ks.Since.Equal(first.Since) {
		t.Errorf("after restart: %+v, want halted for %q since %v", ks, "first", first.Since)
	}
	sum, err := ps.RealizedPnLSince(ctx, day)
	if err != nil || !sum.Equal(decimal.RequireFromString("-5.25")) {
		t.Errorf("realized since %v = %s, error %v; want -5.25", day, sum, err)
	}
	settings, at, err := ps.OrderGuardSettings(ctx)
	var got map[string]string
	if err != nil || json.Unmarshal(settings, &got) != nil || got["mode"] != "dry_run" || at.IsZero() {
		t.Errorf("settings = %s at %v, error %v", settings, at, err)
	}

	if _, err := ps.EndHalt(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if ks, err := ps.KillSwitch(ctx); err != nil || ks != (domain.KillSwitch{}) {
		t.Errorf("after resume: %+v, error %v; want off", ks, err)
	}
}
