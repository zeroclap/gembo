package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

const ready = "wallet-manager starting"

// A private key of the right size. It opens nothing that exists.
const privateKey = startuptest.CredentialKey

// sending is a configuration that sends, outside dev.
var sending = map[string]string{
	"GEMBO_ENV":                        "prod",
	"DATABASE_URL":                     startuptest.UnreachableDatabase,
	"TRANSFER_GUARD_MODE":              "live",
	"TRANSFER_GUARD_INTERNAL_MOVES":    "true",
	"TRANSFER_KEYS_PRIVATE_KEY_BASE64": privateKey,
}

func TestRefusesToStart(t *testing.T) {
	for name, tt := range map[string]struct {
		env  map[string]string // changes to sending; "" unsets
		want string            // the setting the refusal names
	}{
		"unknown environment":           {map[string]string{"GEMBO_ENV": "staging"}, "GEMBO_ENV"},
		"sending with no key":           {map[string]string{"TRANSFER_KEYS_PRIVATE_KEY_BASE64": ""}, "TRANSFER_KEYS_PRIVATE_KEY_BASE64"},
		"dry run with no key":           {map[string]string{"TRANSFER_GUARD_MODE": "dry_run", "TRANSFER_KEYS_PRIVATE_KEY_BASE64": ""}, "TRANSFER_KEYS_PRIVATE_KEY_BASE64"},
		"unusable key":                  {map[string]string{"TRANSFER_KEYS_PRIVATE_KEY_BASE64": "c2hvcnQ="}, "TRANSFER_KEYS_PRIVATE_KEY_BASE64"},
		"unusable key while off":        {map[string]string{"TRANSFER_GUARD_MODE": "off", "TRANSFER_KEYS_PRIVATE_KEY_BASE64": "c2hvcnQ="}, "TRANSFER_KEYS_PRIVATE_KEY_BASE64"},
		"development database password": {map[string]string{"DATABASE_URL": "postgres://gembo:gembo@127.0.0.1:1/gembo"}, "DATABASE_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			startuptest.Fails(t, startuptest.With(sending, tt.env), "refusing to start", tt.want)
		})
	}
	t.Run("an unknown mode", func(t *testing.T) {
		startuptest.Fails(t, startuptest.With(sending, map[string]string{"TRANSFER_GUARD_MODE": "on"}), "transfer guard mode")
	})
	t.Run("no database", func(t *testing.T) {
		startuptest.Fails(t, map[string]string{"GEMBO_ENV": "dev"}, "DATABASE_URL")
	})
}

// The tests below need PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestStarts(t *testing.T) {
	t.Run("sending", func(t *testing.T) {
		startuptest.Starts(t, startuptest.With(sending, map[string]string{"DATABASE_URL": startuptest.Database(t)}), ready)
	})
	t.Run("off needs no key", func(t *testing.T) {
		startuptest.Starts(t, map[string]string{"GEMBO_ENV": "prod", "DATABASE_URL": startuptest.Database(t)}, ready)
	})
}
