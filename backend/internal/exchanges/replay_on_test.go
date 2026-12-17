//go:build e2ereplay

package exchanges

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

func testCfg() *config.Config {
	return &config.Config{Exchanges: []config.ExchangeCfg{
		{ID: "bybit", Enabled: true},
		{ID: "okx", Enabled: false},
	}}
}

// bothCfg enables the two venues a run of several replays.
func bothCfg() *config.Config {
	return &config.Config{Exchanges: []config.ExchangeCfg{
		{ID: "bybit", Enabled: true},
		{ID: "okx", Enabled: true},
	}}
}

// nativeIDOf is the venue's own id of BTC in what an adapter serves, which is
// what tells one venue's recording from another's.
func nativeIDOf(t *testing.T, reg interface {
	Get(string) (base.Exchange, error)
}, id string) string {
	t.Helper()
	ex, err := reg.Get(id)
	if err != nil {
		t.Fatalf("Get %s: %v", id, err)
	}
	if _, ok := ex.(*replay.Client); !ok {
		t.Fatalf("%s adapter is %T, want *replay.Client", id, ex)
	}
	markets, err := ex.Markets(context.Background())
	if err != nil {
		t.Fatalf("%s markets: %v", id, err)
	}
	for _, m := range markets {
		if m.Symbol == "BTC/USDT:USDT" {
			return m.NativeID
		}
	}
	t.Fatalf("%s has no BTC market", id)
	return ""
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

// A run of several venues (issue #238) gives each its own recording.
func TestReplayBuildGivesEachVenueItsOwnRecording(t *testing.T) {
	t.Setenv(ReplayDirEnv, "")
	t.Setenv(replay.DirEnvFor("bybit"), "bybit/testdata/fixtures")
	t.Setenv(replay.DirEnvFor("okx"), "okx/testdata/fixtures")

	reg := BuildPublicRegistry(bothCfg(), discardLogger())

	bybit, okx := nativeIDOf(t, reg, "bybit"), nativeIDOf(t, reg, "okx")
	if bybit == "" || okx == "" || bybit == okx {
		t.Fatalf("BTC is %q on bybit and %q on okx: each venue must serve its own recording", bybit, okx)
	}
}

// A venue's own recording wins over the shared one, which still serves the rest.
func TestReplayBuildOwnRecordingWinsOverTheSharedOne(t *testing.T) {
	t.Setenv(ReplayDirEnv, "bybit/testdata/fixtures")
	t.Setenv(replay.DirEnvFor("okx"), "okx/testdata/fixtures")

	reg := BuildPublicRegistry(bothCfg(), discardLogger())

	shared := nativeIDOf(t, reg, "bybit")
	own := nativeIDOf(t, reg, "okx")
	if shared == own {
		t.Fatalf("okx serves %q, which is what the shared recording gives bybit: its own must win", own)
	}
}

func TestReplayBuildSharedRecordingStillServesEveryVenue(t *testing.T) {
	t.Setenv(ReplayDirEnv, "bybit/testdata/fixtures")

	reg := BuildPublicRegistry(bothCfg(), discardLogger())

	if a, b := nativeIDOf(t, reg, "bybit"), nativeIDOf(t, reg, "okx"); a != b {
		t.Fatalf("one directory is every venue's recording, got %q and %q", a, b)
	}
}

// A venue with no recording to replay is left out: it is never served live, even
// when another venue is replayed beside it.
func TestReplayBuildLeavesOutAVenueWithNoRecording(t *testing.T) {
	t.Setenv(ReplayDirEnv, "")
	t.Setenv(replay.DirEnvFor("okx"), "okx/testdata/fixtures")

	reg := BuildPublicRegistry(bothCfg(), discardLogger())

	if ids := reg.IDs(); len(ids) != 1 || ids[0] != "okx" {
		t.Fatalf("registry ids = %v, want only okx, which has a recording", ids)
	}
}

// The variable of a venue that is not enabled asks for nothing.
func TestReplayBuildIgnoresTheVariableOfADisabledVenue(t *testing.T) {
	t.Setenv(ReplayDirEnv, "")
	t.Setenv(replay.DirEnvFor("okx"), "okx/testdata/fixtures") // testCfg disables okx

	reg := BuildPublicRegistry(testCfg(), discardLogger())

	ex, _ := reg.Get("bybit")
	if _, ok := ex.(*replay.Client); ok {
		t.Fatal("replay must be asked for by an enabled venue")
	}
}

func TestReplayBuildFailsClosedOnABadRecordingOfOneVenue(t *testing.T) {
	t.Setenv(ReplayDirEnv, "")
	t.Setenv(replay.DirEnvFor("bybit"), "bybit/testdata/fixtures")
	t.Setenv(replay.DirEnvFor("okx"), t.TempDir()) // empty: cannot load

	reg := BuildPublicRegistry(bothCfg(), discardLogger())

	if ids := reg.IDs(); len(ids) != 1 || ids[0] != "bybit" {
		t.Fatalf("registry ids = %v, want only bybit: okx has nothing to replay and must not go live", ids)
	}
}

// A run that measures how long a quote change takes to be served asks the replay
// to move named symbols (issue #249); without the variable nothing moves.
func TestReplayBuildDriftsOnlyTheSymbolsItIsGiven(t *testing.T) {
	t.Setenv(ReplayDirEnv, "bybit/testdata/fixtures")
	bid := func(drift string) (first, second string) {
		t.Setenv(replay.DriftEnv, drift)
		reg := BuildPublicRegistry(testCfg(), discardLogger())
		ex, _ := reg.Get("bybit")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ch, err := ex.Tickers(ctx, []string{"BTC/USDT:USDT"})
		if err != nil {
			t.Fatal(err)
		}
		a, b := <-ch, <-ch
		return a.Bid.String(), b.Bid.String()
	}

	if a, b := bid(""); a != b {
		t.Errorf("with no drift the quote moved: %s then %s", a, b)
	}
	if a, b := bid(" ,BTC/USDT:USDT, "); a == b {
		t.Errorf("with BTC named the quote stayed at %s", a)
	}
	if a, b := bid("ETH/USDT:USDT"); a != b {
		t.Errorf("a quote of a symbol that is not named moved: %s then %s", a, b)
	}
}
