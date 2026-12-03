package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestCloseReturnsAfterMigrations(t *testing.T) {
	ps, err := pgstore.New(context.Background(), startuptest.Database(t))
	if err != nil {
		t.Fatal(err)
	}
	// Twice: the second run finds nothing to apply and must release too.
	for range 2 {
		if err := ps.RunMigrations(); err != nil {
			t.Fatal(err)
		}
	}

	closed := make(chan struct{})
	go func() {
		ps.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return: the migrations kept a connection")
	}
}
