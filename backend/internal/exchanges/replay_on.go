//go:build e2ereplay

package exchanges

import (
	"log/slog"
	"os"
	"strings"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// ReplayDirEnv names the environment variable that points a binary built with
// the e2ereplay tag at a fixture directory (see internal/exchanges/replay).
const ReplayDirEnv = replay.DirEnv

// replayRegistry is compiled only into the replay variant of the collector
// that the public-data e2e (issue #7, `make e2e-public MODE=replay`) builds.
// When ReplayDirEnv is set, every enabled exchange is served from the fixtures
// in that directory instead of the network. A run of several venues (issue
// #238) gives each its own recording in replay.DirEnvFor(id), which wins over
// ReplayDirEnv for that exchange. When none of them is set the binary behaves
// like a normal one, so a stray tagged build still cannot silently replay.
//
// A fixture directory that cannot be loaded, and an enabled exchange that has
// no recording to replay, leave that exchange out of the registry, which makes
// the collector exit ("no exchanges enabled") when none is left, rather than
// fall back to live data.
func replayRegistry(cfg *config.Config, logger *slog.Logger) (*base.Registry, bool) {
	shared := os.Getenv(ReplayDirEnv)
	if !replayRequested(cfg, shared) {
		return nil, false
	}
	reg := base.NewRegistry()
	var opts []replay.Option
	if drift := splitSymbols(os.Getenv(replay.DriftEnv)); len(drift) > 0 {
		opts = append(opts, replay.WithDrift(drift...))
	}
	for _, ecfg := range cfg.Exchanges {
		if !ecfg.Enabled {
			continue
		}
		dir := os.Getenv(replay.DirEnvFor(ecfg.ID))
		if dir == "" {
			dir = shared
		}
		if dir == "" {
			logger.Error("replay exchange has no recording", "exchange", ecfg.ID, "env", replay.DirEnvFor(ecfg.ID))
			continue
		}
		ex, err := replay.New(logger, ecfg.ID, dir, opts...)
		if err != nil {
			logger.Error("replay exchange unavailable", "exchange", ecfg.ID, "dir", dir, "error", err)
			continue
		}
		reg.Register(ex.Adapter())
	}
	return reg, true
}

// replayRequested reports whether the environment asks for replay: the shared
// directory is set, or an enabled exchange has a directory of its own.
func replayRequested(cfg *config.Config, shared string) bool {
	if shared != "" {
		return true
	}
	for _, ecfg := range cfg.Exchanges {
		if ecfg.Enabled && os.Getenv(replay.DirEnvFor(ecfg.ID)) != "" {
			return true
		}
	}
	return false
}

// splitSymbols reads a comma-separated list, leaving out what is blank.
func splitSymbols(list string) []string {
	var out []string
	for _, s := range strings.Split(list, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
