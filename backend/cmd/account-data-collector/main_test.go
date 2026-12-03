package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

const ready = "account-data-collector starting"

// complete is a configuration the account-data-collector starts with outside dev, once its
// DATABASE_URL points at a database.
var complete = map[string]string{
	"GEMBO_ENV":                         "prod",
	"CREDENTIALS_ENCRYPTION_KEY_BASE64": startuptest.CredentialKey,
	"DATABASE_URL":                      startuptest.UnreachableDatabase,
	"PPROF_ADDR":                        "127.0.0.1:0",
}

func TestRefusesToStart(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string // changes to complete; "" unsets
		want string            // the setting the refusal names
	}{
		{"unknown environment", map[string]string{"GEMBO_ENV": "staging"}, "GEMBO_ENV"},
		{
			"unset environment is prod",
			map[string]string{"GEMBO_ENV": "", "CREDENTIALS_ENCRYPTION_KEY_BASE64": ""},
			"CREDENTIALS_ENCRYPTION_KEY_BASE64",
		},
		{"no credential key", map[string]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64": ""}, "CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		{
			"no credential key in ci",
			map[string]string{"GEMBO_ENV": "ci", "CREDENTIALS_ENCRYPTION_KEY_BASE64": ""},
			"CREDENTIALS_ENCRYPTION_KEY_BASE64",
		},
		{"unusable credential key", map[string]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64": "c2hvcnQ="}, "CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		{
			"development database password",
			map[string]string{"DATABASE_URL": "postgres://gembo:gembo@127.0.0.1:1/gembo"},
			"DATABASE_URL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startuptest.Fails(t, startuptest.With(complete, tt.env), "refusing to start", tt.want)
		})
	}

	t.Run("no database", func(t *testing.T) {
		startuptest.Fails(t, startuptest.With(complete, map[string]string{"DATABASE_URL": ""}), "DATABASE_URL is required")
	})
}

// The tests below need PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestStoredCredentials(t *testing.T) {
	t.Run("one not encrypted is refused", func(t *testing.T) {
		db := startuptest.Database(t)
		startuptest.SeedCredential(t, db, false)
		startuptest.Fails(t, startuptest.With(complete, map[string]string{"DATABASE_URL": db}),
			"refusing to start", "exchange_credentials", "enc:v1:")
	})

	t.Run("encrypted starts", func(t *testing.T) {
		db := startuptest.Database(t)
		startuptest.SeedCredential(t, db, true)
		startuptest.Starts(t, startuptest.With(complete, map[string]string{"DATABASE_URL": db}), ready)
	})

	t.Run("dev accepts one not encrypted", func(t *testing.T) {
		db := startuptest.Database(t)
		startuptest.SeedCredential(t, db, false)
		startuptest.Starts(t, startuptest.With(complete, map[string]string{"GEMBO_ENV": "dev", "DATABASE_URL": db}), ready)
	})
}
