package postgres_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	"github.com/zeroclap/gembo/internal/store"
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

// The users who could resume before there was a staff right are staff; a new
// one is only when made so. The column the release before this one reads is
// still there and written. Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestStaffRight(t *testing.T) {
	ctx := context.Background()
	db := startuptest.Database(t)
	ps, err := pgstore.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}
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

	migrate("044_platform_halts.down.sql")
	if _, err := conn.Exec(ctx, `INSERT INTO users (email, password_hash, can_resume) VALUES
		('resumer@example.test', 'x', TRUE), ('before@example.test', 'x', FALSE)`); err != nil {
		t.Fatal(err)
	}
	migrate("044_platform_halts.up.sql")

	for _, u := range []*domain.User{
		{Email: "plain@example.test", PasswordHash: "x"},
		{Email: "staff@example.test", PasswordHash: "x", IsStaff: true},
	} {
		if err := ps.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for email, want := range map[string]bool{
		"resumer@example.test": true, "before@example.test": false,
		"plain@example.test": false, "staff@example.test": true,
	} {
		byEmail, err := ps.GetUserByEmail(ctx, email)
		if err != nil || byEmail == nil {
			t.Fatalf("%s: %v %v", email, byEmail, err)
		}
		byID, err := ps.GetUserByID(ctx, byEmail.ID)
		if err != nil || byID == nil {
			t.Fatalf("%s by id: %v %v", email, byID, err)
		}
		if byEmail.IsStaff != want || byID.IsStaff != want {
			t.Errorf("%s is staff = %v by email, %v by id, want %v", email, byEmail.IsStaff, byID.IsStaff, want)
		}
	}
	var old bool
	if err := conn.QueryRow(ctx, `SELECT can_resume FROM users WHERE email = 'staff@example.test'`).Scan(&old); err != nil || !old {
		t.Errorf("can_resume of a new staff user = %v (%v)", old, err)
	}
}

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestDeleteUserRefusesWhileAPositionIsLive(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t) // an opening position

	d, err := ps.DeleteUser(ctx, "startup@example.test", true)
	if !errors.Is(err, pgstore.ErrUserHasLivePositions) {
		t.Fatalf("err = %v, want ErrUserHasLivePositions", err)
	}
	if d == nil || d.LivePositions != 1 || d.Applied {
		t.Fatalf("deletion = %+v, want one live position and nothing applied", d)
	}
	if u, _ := ps.GetUserByID(ctx, p.UserID); u == nil {
		t.Fatal("the user was deleted although a position is live")
	}
}

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestDeleteUserPreviewChangesNothingAndApplyRemovesEverything(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	p.Status = domain.PositionStatusClosed
	if err := ps.UpdatePosition(ctx, p); err != nil {
		t.Fatal(err)
	}

	// Preview: the counts are exact and nothing is removed.
	d, err := ps.DeleteUser(ctx, "startup@example.test", false)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if d.Applied || d.Positions != 1 || d.Credentials != 2 {
		t.Fatalf("preview = %+v, want 1 position and 2 credentials, not applied", d)
	}
	if u, _ := ps.GetUserByID(ctx, p.UserID); u == nil {
		t.Fatal("a preview deleted the user")
	}
	if got, _ := ps.GetPosition(ctx, p.UserID, p.ID); got == nil {
		t.Fatal("a preview deleted the position")
	}

	d, err = ps.DeleteUser(ctx, "startup@example.test", true)
	if err != nil || !d.Applied {
		t.Fatalf("apply: %+v, %v", d, err)
	}
	if u, _ := ps.GetUserByID(ctx, p.UserID); u != nil {
		t.Fatal("the user is still there")
	}
	creds, _ := ps.ListExchangeCredentialsByUserID(ctx, p.UserID)
	if len(creds) != 0 {
		t.Fatalf("credentials left behind: %d", len(creds))
	}
	if got, _ := ps.GetPosition(ctx, p.UserID, p.ID); got != nil {
		t.Fatal("the position is still there")
	}

	if _, err := ps.DeleteUser(ctx, "startup@example.test", true); !errors.Is(err, pgstore.ErrUserNotFound) {
		t.Fatalf("second delete: err = %v, want ErrUserNotFound", err)
	}
}

// A position keeps the credentials of both its legs, also once it is closed, so
// neither can be deleted (issue #147). Needs PostgreSQL
// (GEMBO_TEST_DATABASE_URL).
func TestDeleteExchangeCredentialThatAPositionRefersTo(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t) // an opening position

	refused := func(when string) {
		t.Helper()
		for leg, id := range map[string]string{"long": p.LongCredentialID, "short": p.ShortCredentialID} {
			deleted, err := ps.DeleteExchangeCredential(ctx, p.UserID, id)
			if !errors.Is(err, store.ErrCredentialInUse) || deleted {
				t.Errorf("%s, the %s leg's: deleted %v, err %v, want ErrCredentialInUse", when, leg, deleted, err)
			}
			if c, err := ps.GetExchangeCredentialByID(ctx, p.UserID, id); err != nil || c == nil {
				t.Errorf("%s, the %s leg's credential is gone: %v", when, leg, err)
			}
		}
	}
	refused("opening")
	p.Status = domain.PositionStatusClosed
	if err := ps.UpdatePosition(ctx, p); err != nil {
		t.Fatal(err)
	}
	refused("closed")

	unused := &domain.ExchangeCredential{UserID: p.UserID, ExchangeID: "bybit", Title: "unused", APIKey: "test-key", APISecret: "test-secret"}
	if err := ps.CreateExchangeCredential(ctx, unused); err != nil {
		t.Fatal(err)
	}
	if deleted, err := ps.DeleteExchangeCredential(ctx, p.UserID, unused.ID); err != nil || !deleted {
		t.Errorf("one no position refers to: deleted %v, err %v", deleted, err)
	}
}
