//go:build e2ereplay

package exchanges

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

func testCfg() *config.Config {
	return &config.Config{Exchanges: []config.ExchangeCfg{
		{ID: "bybit", Enabled: true},
		{ID: "okx", Enabled: false},
	}}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestReplayBuildServesFixturesWhenDirSet(t *testing.T) {
	t.Setenv(ReplayDirEnv, "bybit/testdata/fixtures")

	reg := BuildPublicRegistry(testCfg(), discardLogger())

	if ids := reg.IDs(); len(ids) != 1 || ids[0] != "bybit" {
		t.Fatalf("registry ids = %v, want only the enabled exchange", ids)
	}
	ex, _ := reg.Get("bybit")
	if _, ok := ex.(*replay.Client); !ok {
		t.Fatalf("bybit adapter is %T, want *replay.Client", ex)
	}
	markets, err := ex.Markets(context.Background())
	if err != nil || len(markets) == 0 {
		t.Fatalf("Markets = %v, %v; want recorded markets", markets, err)
	}
}

func TestReplayBuildWithoutDirBehavesLikeProduction(t *testing.T) {
	t.Setenv(ReplayDirEnv, "")

	reg := BuildPublicRegistry(testCfg(), discardLogger())

	ex, _ := reg.Get("bybit")
	if _, ok := ex.(*replay.Client); ok {
		t.Fatal("replay must be opt-in via the environment variable")
	}
}

func TestReplayBuildFailsClosedOnBadFixtures(t *testing.T) {
	t.Setenv(ReplayDirEnv, t.TempDir()) // empty dir: fixtures cannot load

	reg := BuildPublicRegistry(testCfg(), discardLogger())

	if n := len(reg.All()); n != 0 {
		t.Fatalf("registry has %d exchanges, want 0 (no fallback to live data)", n)
	}
}
