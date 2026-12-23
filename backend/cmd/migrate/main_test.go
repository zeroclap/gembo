package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

const done = "database migrated"

func TestRefusesToRun(t *testing.T) {
	t.Run("development database password", func(t *testing.T) {
		startuptest.Fails(t, map[string]string{"DATABASE_URL": "postgres://gembo:gembo@127.0.0.1:1/gembo"},
			"refusing to start", "DATABASE_URL")
	})
	t.Run("unknown environment", func(t *testing.T) {
		startuptest.Fails(t, map[string]string{"GEMBO_ENV": "staging"}, "refusing to start", "GEMBO_ENV")
	})
	t.Run("no database", func(t *testing.T) {
		startuptest.Fails(t, map[string]string{"GEMBO_ENV": "prod"}, "DATABASE_URL is required")
	})
}

func TestDatabaseThatCannotBeReachedFails(t *testing.T) {
	startuptest.Fails(t, map[string]string{"DATABASE_URL": startuptest.UnreachableDatabase}, "postgres connect")
}

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestMigrates(t *testing.T) {
	env := map[string]string{"DATABASE_URL": startuptest.Database(t)}
	startuptest.Starts(t, env, done)
	// Again: the next release may bring nothing new.
	startuptest.Starts(t, env, done)
}
