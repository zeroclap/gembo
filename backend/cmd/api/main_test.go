package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

const ready = "api server starting"

// complete is a configuration the api starts with outside dev.
var complete = map[string]string{
	"GEMBO_ENV":                         "prod",
	"AUTH_JWT_SECRET":                   startuptest.JWTSecret,
	"CREDENTIALS_ENCRYPTION_KEY_BASE64": startuptest.CredentialKey,
	"SERVER_HOST":                       "127.0.0.1",
	"SERVER_PORT":                       "0",
}

func TestRefusesToStart(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string // changes to complete; "" unsets
		want string            // the setting the refusal names
	}{
		{"unknown environment", map[string]string{"GEMBO_ENV": "staging"}, "GEMBO_ENV"},
		{"unset environment is prod", map[string]string{"GEMBO_ENV": "", "AUTH_JWT_SECRET": ""}, "AUTH_JWT_SECRET"},
		{"no JWT secret", map[string]string{"AUTH_JWT_SECRET": ""}, "AUTH_JWT_SECRET"},
		{"no JWT secret in ci", map[string]string{"GEMBO_ENV": "ci", "AUTH_JWT_SECRET": ""}, "AUTH_JWT_SECRET"},
		{"published JWT secret", map[string]string{"AUTH_JWT_SECRET": "gembo-dev-secret-change-in-production"}, "AUTH_JWT_SECRET"},
		{"short JWT secret", map[string]string{"AUTH_JWT_SECRET": "short"}, "AUTH_JWT_SECRET"},
		{"no credential key", map[string]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64": ""}, "CREDENTIALS_ENCRYPTION_KEY_BASE64"},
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
}

func TestStarts(t *testing.T) {
	t.Run("complete configuration without a database", func(t *testing.T) {
		startuptest.Starts(t, complete, ready)
	})

	dev := map[string]string{"GEMBO_ENV": "dev", "SERVER_HOST": "127.0.0.1", "SERVER_PORT": "0"}
	t.Run("dev needs no secrets", func(t *testing.T) {
		startuptest.Starts(t, dev, ready)
	})

	t.Run("dev without a JWT secret makes its own", func(t *testing.T) {
		startuptest.Starts(t, dev, "using a random secret")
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
