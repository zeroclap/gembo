//go:build !e2ereplay

package exchanges

import (
	"io"
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
	bybitex "github.com/zeroclap/gembo/internal/exchanges/bybit"
)

// A production build must ignore the replay environment variable: no
// configuration may make it serve recorded data instead of live data.
func TestProductionBuildIgnoresReplayEnv(t *testing.T) {
	t.Setenv("GEMBO_E2E_REPLAY_DIR", "bybit/testdata/fixtures")
	t.Setenv("GEMBO_E2E_REPLAY_DIR_BYBIT", "bybit/testdata/fixtures") // a venue's own recording, issue #238

	cfg := &config.Config{Exchanges: []config.ExchangeCfg{{ID: "bybit", Enabled: true}}}
	reg := BuildPublicRegistry(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ex, err := reg.Get("bybit")
	if err != nil {
		t.Fatalf("Get bybit: %v", err)
	}
	if _, ok := ex.(*bybitex.Client); !ok {
		t.Fatalf("bybit adapter is %T, want the live *bybit.Client", ex)
	}
}
