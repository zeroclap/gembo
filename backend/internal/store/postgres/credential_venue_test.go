package postgres_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL).

// The venues a key can be stored for: every one the factory builds a private
// client for, and gate, which was allowed before. Down, migrations 025 to 027
// keep the stored keys of the venue they added and take no new one.
func TestCredentialVenues(t *testing.T) {
	ctx := context.Background()
	ps, conn := migrationDatabase(t, startuptest.Database(t))
	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}
	user := &domain.User{Email: "venues@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	add := func(venue string) error {
		return ps.CreateExchangeCredential(ctx, &domain.ExchangeCredential{
			UserID: user.ID, ExchangeID: venue, Title: venue, APIKey: "test-key", APISecret: "test-secret",
		})
	}
	for _, venue := range []string{"aster", "binance", "bybit", "gate", "hyperliquid", "okx", "whitebit"} {
		if err := add(venue); err != nil {
			t.Errorf("%s: %v", venue, err)
		}
	}
	if err := add("htx"); err == nil {
		t.Error("a key was stored for a venue with no private client")
	}

	migrate := func(conn *pgx.Conn, file string) {
		t.Helper()
		sql, err := os.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	for _, m := range []struct{ venue, file string }{
		{"whitebit", "027_allow_whitebit_credentials"},
		{"hyperliquid", "026_allow_hyperliquid_credentials"},
		{"aster", "025_allow_aster_credentials"},
	} {
		migrate(conn, m.file+".down.sql")
		var kept int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM exchange_credentials WHERE exchange_id = $1`, m.venue).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if kept != 1 {
			t.Errorf("%d stored %s keys after down, want 1", kept, m.venue)
		}
		if err := add(m.venue); err == nil {
			t.Errorf("a new %s key was stored after down", m.venue)
		}
	}
	// Up again. 025 and 026 are checked against the rows, so neither can go back up
	// while a key of a later venue is stored; 027 allows all of them.
	migrate(conn, "027_allow_whitebit_credentials.up.sql")
	for _, venue := range []string{"aster", "hyperliquid", "whitebit"} {
		if err := add(venue); err != nil {
			t.Errorf("%s after up again: %v", venue, err)
		}
	}
}
