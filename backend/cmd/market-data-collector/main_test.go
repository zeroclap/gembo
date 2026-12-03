package main

import (
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/startuptest"
)

func TestMain(m *testing.M) { startuptest.Main(m, main) }

func TestRefusesUnknownEnvironment(t *testing.T) {
	startuptest.Fails(t, map[string]string{"GEMBO_ENV": "staging"}, "refusing to start", "GEMBO_ENV")
}

// This binary uses no secret. With no exchange configured it stops right after
// the startup check, which shows the check let it through without reaching
// any venue.
func TestNeedsNoSecrets(t *testing.T) {
	for _, env := range []string{"", "ci", "prod"} {
		t.Run("GEMBO_ENV="+env, func(t *testing.T) {
			startuptest.Fails(t, map[string]string{"GEMBO_ENV": env}, "no exchanges enabled")
		})
	}
}
