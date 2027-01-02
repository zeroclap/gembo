package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

const ready = "admin api server starting"

const adminSecret = "startup-test-admin-secret-0123456789ab"

// complete is a configuration admin-api starts with outside dev, but for the
// database, which each test names.
var complete = map[string]string{
	"GEMBO_ENV":             "prod",
	"AUTH_ADMIN_JWT_SECRET": adminSecret,
	"DATABASE_URL":          startuptest.UnreachableDatabase,
	"ADMIN_API_PORT":        "0",
	"EXCHANGES":             "bybit,okx",
}

// Issue #398: the admin API signs with a key of its own and holds no secret of
// the private API's or of a venue.
func TestRefusesToStart(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string // changes to complete; "" unsets
		want string            // the setting the refusal names
	}{
		{"unknown environment", map[string]string{"GEMBO_ENV": "staging"}, "GEMBO_ENV"},
		{"unset environment is prod", map[string]string{"GEMBO_ENV": "", "AUTH_ADMIN_JWT_SECRET": ""}, "AUTH_ADMIN_JWT_SECRET"},
		{"no signing key in ci", map[string]string{"GEMBO_ENV": "ci", "AUTH_ADMIN_JWT_SECRET": ""}, "AUTH_ADMIN_JWT_SECRET"},
		{"published signing key", map[string]string{"AUTH_ADMIN_JWT_SECRET": "gembo-dev-secret-change-in-production"}, "AUTH_ADMIN_JWT_SECRET"},
		{"short signing key", map[string]string{"AUTH_ADMIN_JWT_SECRET": "short"}, "AUTH_ADMIN_JWT_SECRET"},
		{"the private API's signing key", map[string]string{"AUTH_JWT_SECRET": startuptest.JWTSecret}, "AUTH_JWT_SECRET"},
		{"the credential key", map[string]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64": startuptest.CredentialKey}, "CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		{"the notifications key", map[string]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64": startuptest.NotificationKey}, "NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		{"the private transfer key", map[string]string{"TRANSFER_KEYS_PRIVATE_KEY_BASE64": startuptest.CredentialKey}, "TRANSFER_KEYS_PRIVATE_KEY_BASE64"},
		{"an exchange key", map[string]string{"BYBIT_API_KEY": "k"}, "BYBIT_API_KEY"},
		{"development database password", map[string]string{"DATABASE_URL": "postgres://gembo:gembo@127.0.0.1:1/gembo"}, "DATABASE_URL"},
		{"no database", map[string]string{"DATABASE_URL": ""}, "DATABASE_URL"},
		{"no database in dev", map[string]string{"GEMBO_ENV": "dev", "DATABASE_URL": ""}, "DATABASE_URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startuptest.Fails(t, startuptest.With(complete, tt.env), "refusing to start", tt.want)
		})
	}
}

func TestStarts(t *testing.T) {
	t.Run("complete configuration", func(t *testing.T) {
		startuptest.Starts(t, startuptest.With(complete, map[string]string{"DATABASE_URL": startuptest.Database(t)}), ready)
	})
	t.Run("dev without a signing key makes its own", func(t *testing.T) {
		env := map[string]string{"GEMBO_ENV": "dev", "DATABASE_URL": startuptest.Database(t), "ADMIN_API_PORT": "0"}
		startuptest.Starts(t, env, "using a random secret")
	})
}
