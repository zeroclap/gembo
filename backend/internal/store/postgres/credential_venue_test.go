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
// client for, and gate, which was allowed before. Down, migration 025 keeps the
// stored Aster keys and takes no new one.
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
	for _, venue := range []string{"aster", "binance", "bybit", "gate", "okx"} {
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
	migrate(conn, "025_allow_aster_credentials.down.sql")
	var kept int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM exchange_credentials WHERE exchange_id = 'aster'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Errorf("%d stored Aster keys after down, want 1", kept)
	}
	if err := add("aster"); err == nil {
		t.Error("a new Aster key was stored after down")
	}
	migrate(conn, "025_allow_aster_credentials.up.sql")
	if err := add("aster"); err != nil {
		t.Errorf("after up again: %v", err)
	}
}
