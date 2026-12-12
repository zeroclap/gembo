//go:build e2ereplay

package exchanges

import (
	"log/slog"
	"os"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// ReplayDirEnv names the environment variable that points a binary built with
// the e2ereplay tag at a fixture directory (see internal/exchanges/replay).
const ReplayDirEnv = "GEMBO_E2E_REPLAY_DIR"

// replayRegistry is compiled only into the replay variant of the collector
// that the public-data e2e (issue #7, `make e2e-public MODE=replay`) builds.
// When ReplayDirEnv is set, every enabled exchange is served from the fixtures
// in that directory instead of the network. When it is unset the binary behaves
// like a normal one, so a stray tagged build still cannot silently replay.
//
// A fixture directory that cannot be loaded leaves the registry empty, which
// makes the collector exit ("no exchanges enabled") rather than fall back to
// live data.
func replayRegistry(cfg *config.Config, logger *slog.Logger) (*base.Registry, bool) {
	dir := os.Getenv(ReplayDirEnv)
	if dir == "" {
		return nil, false
	}
	reg := base.NewRegistry()
	for _, ecfg := range cfg.Exchanges {
		if !ecfg.Enabled {
			continue
		}
		ex, err := replay.New(logger, ecfg.ID, dir)
		if err != nil {
			logger.Error("replay exchange unavailable", "exchange", ecfg.ID, "dir", dir, "error", err)
			continue
		}
		reg.Register(ex.Adapter())
	}
	return reg, true
}
