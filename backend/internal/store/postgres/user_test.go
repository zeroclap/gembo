package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestCountUnencryptedExchangeCredentials(t *testing.T) {
	ctx := context.Background()
	db := startuptest.Database(t)
	startuptest.SeedCredential(t, db, true)

	ps, err := pgstore.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()

	count := func() int {
		t.Helper()
		n, err := ps.CountUnencryptedExchangeCredentials(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	set := func(key, secret string, passphrase any) {
		t.Helper()
		if _, err := conn.Exec(ctx, `UPDATE exchange_credentials SET api_key = $1, api_secret = $2, passphrase = $3`,
			key, secret, passphrase); err != nil {
			t.Fatal(err)
		}
	}

	if n := count(); n != 0 {
		t.Fatalf("saved with a key: count = %d, want 0", n)
	}
	const enc = "enc:v1:abc"
	tests := []struct {
		name        string
		key, secret string
		passphrase  any
		want        int
	}{
		{"all encrypted", enc, enc, enc, 0},
		{"no passphrase", enc, enc, nil, 0},
		{"empty passphrase", enc, enc, "", 0},
		{"plain key", "plain", enc, nil, 1},
		{"plain secret", enc, "plain", nil, 1},
		{"plain passphrase", enc, enc, "plain", 1},
		{"prefix not at the start", "x" + enc, enc, nil, 1},
		{"every field plain is still one row", "plain", "plain", "plain", 1},
	}
	for _, tt := range tests {
		set(tt.key, tt.secret, tt.passphrase)
		if n := count(); n != tt.want {
			t.Errorf("%s: count = %d, want %d", tt.name, n, tt.want)
		}
	}
}
