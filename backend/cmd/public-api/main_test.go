package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

const ready = "public api server starting"

// complete is a configuration public-api starts with outside dev: no secret.
var complete = map[string]string{
	"GEMBO_ENV":   "prod",
	"EXCHANGES":   "bybit,okx",
	"SERVER_HOST": "127.0.0.1",
	"SERVER_PORT": "0",
}

func TestRefusesToStart(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string // changes to complete; "" unsets
		want string            // what the refusal names
	}{
		{"unknown environment", map[string]string{"GEMBO_ENV": "staging"}, "GEMBO_ENV"},
		{"a database", map[string]string{"DATABASE_URL": startuptest.UnreachableDatabase}, "DATABASE_URL"},
		{"a token secret", map[string]string{"AUTH_JWT_SECRET": startuptest.JWTSecret}, "AUTH_JWT_SECRET"},
		{"the admin API's token secret", map[string]string{"AUTH_ADMIN_JWT_SECRET": startuptest.JWTSecret}, "AUTH_ADMIN_JWT_SECRET"},
		{"a credential key", map[string]string{"CREDENTIALS_ENCRYPTION_KEY_BASE64": startuptest.CredentialKey}, "CREDENTIALS_ENCRYPTION_KEY_BASE64"},
		{"a notifications key", map[string]string{"NOTIFICATIONS_ENCRYPTION_KEY_BASE64": startuptest.NotificationKey}, "NOTIFICATIONS_ENCRYPTION_KEY_BASE64"},
		{"a private transfer key", map[string]string{"TRANSFER_KEYS_PRIVATE_KEY_BASE64": startuptest.CredentialKey}, "TRANSFER_KEYS_PRIVATE_KEY_BASE64"},
		{"an exchange key, unset environment is prod", map[string]string{"GEMBO_ENV": "", "BYBIT_API_KEY": "k"}, "BYBIT_API_KEY"},
		{"an exchange secret in ci", map[string]string{"GEMBO_ENV": "ci", "OKX_API_SECRET": "s"}, "OKX_API_SECRET"},
		{"an exchange passphrase", map[string]string{"OKX_API_PASSPHRASE": "p"}, "OKX_API_PASSPHRASE"},
		{"no exchange", map[string]string{"EXCHANGES": ""}, "no exchanges enabled"},
		{"an inactive exchange", map[string]string{"EXCHANGES": "bybit,htx"}, "inactive"},
		{"wildcard web origin", map[string]string{"GEMBO_WEB_ORIGINS": "https://*.example.com"}, "GEMBO_WEB_ORIGINS"},
		{"a proxy that is no network", map[string]string{"PUBLIC_API_TRUSTED_PROXIES": "everything"}, "PUBLIC_API_TRUSTED_PROXIES"},
		{"a negative limit", map[string]string{"PUBLIC_API_MAX_SOCKETS": "-1"}, "max_sockets"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := startuptest.With(complete, tt.env)
			want := []string{tt.want}
			if tt.want != "inactive" {
				want = append(want, "refusing to start")
			}
			startuptest.Fails(t, env, want...)
		})
	}
}

func TestStarts(t *testing.T) {
	t.Run("with no secret and no Redis yet", func(t *testing.T) {
		startuptest.Starts(t, complete, ready)
	})
	t.Run("dev takes a shared environment file's secrets", func(t *testing.T) {
		startuptest.Starts(t, startuptest.With(complete, map[string]string{
			"GEMBO_ENV": "dev", "AUTH_JWT_SECRET": startuptest.JWTSecret, "DATABASE_URL": startuptest.UnreachableDatabase,
		}), ready)
	})
}
