package postgres_test

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL).

// A release that is rolled back to finds the schema of the newer one (issue #76).
func TestDatabaseFromANewerReleaseIsLeftAlone(t *testing.T) {
	url := startuptest.Database(t)
	ps, conn := migrationDatabase(t, url)
	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}

	for _, dirty := range []bool{false, true} {
		if _, err := conn.Exec(context.Background(), "UPDATE schema_migrations SET version = 9999, dirty = $1", dirty); err != nil {
			t.Fatal(err)
		}
		if err := ps.RunMigrations(); err != nil {
			t.Fatalf("dirty=%t: %v", dirty, err)
		}
		var version int
		var stillDirty bool
		if err := conn.QueryRow(context.Background(), "SELECT version, dirty FROM schema_migrations").Scan(&version, &stillDirty); err != nil {
			t.Fatal(err)
		}
		if version != 9999 || stillDirty != dirty {
			t.Errorf("schema_migrations changed to version %d, dirty %t", version, stillDirty)
		}
	}
}

func TestFailedMigration(t *testing.T) {
	ps, conn := migrationDatabase(t, startuptest.Database(t))
	before := fstest.MapFS{
		"001_first.up.sql": {Data: []byte("CREATE TABLE first (id int);")},
	}
	broken := fstest.MapFS{
		"001_first.up.sql":  before["001_first.up.sql"],
		"002_second.up.sql": {Data: []byte("CREATE TABLE half (id int); SELECT no_such_function();")},
	}
	if err := ps.RunMigrationsFrom(before); err != nil {
		t.Fatal(err)
	}

	if err := ps.RunMigrationsFrom(broken); err == nil {
		t.Fatal("a migration that fails must be an error")
	}
	// The whole file is one transaction, which the runbook relies on when it
	// has the database marked as the version before.
	var half *string
	if err := conn.QueryRow(context.Background(), "SELECT to_regclass('half')::text").Scan(&half); err != nil {
		t.Fatal(err)
	}
	if half != nil {
		t.Error("the failed migration left its first statement behind")
	}
	if err := ps.RunMigrationsFrom(broken); err == nil {
		t.Error("the release with the failed migration must keep failing")
	}
	if err := ps.RunMigrationsFrom(before); err != nil {
		t.Errorf("the release before it must still start: %v", err)
	}
}

func migrationDatabase(t *testing.T, url string) (*pgstore.Store, *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	ps, err := pgstore.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ps.Close)
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return ps, conn
}
