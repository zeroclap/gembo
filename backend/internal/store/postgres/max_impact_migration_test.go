package postgres_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Migration 018 renames the typed slippage of a stepped open to the max impact
// it now is (issue #177): what a position was opened with is kept. Needs
// PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestMaxImpactMigrationKeepsTheStoredSlippage(t *testing.T) {
	ctx := context.Background()
	ps, p, db := ordersFixtureAt(t)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	migrate := func(file string) {
		t.Helper()
		sql, err := os.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}

	migrate("018_add_max_impact.down.sql")
	if _, err := conn.Exec(ctx, `UPDATE positions SET slippage_pct = 0.25 WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	migrate("018_add_max_impact.up.sql")

	got, err := ps.GetPosition(ctx, p.UserID, p.ID)
	if err != nil || got == nil || !got.MaxImpactPct.Equal(decimal.RequireFromString("0.25")) {
		t.Errorf("got %+v, %v; want the slippage that was stored", got, err)
	}
}
