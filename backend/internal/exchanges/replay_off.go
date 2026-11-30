//go:build !e2ereplay

package exchanges

import (
	"log/slog"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// replayRegistry is the production stub: replay is not compiled in, so no
// environment variable can make a binary serve recorded data instead of live
// exchange data. See replay_on.go.
func replayRegistry(*config.Config, *slog.Logger) (*base.Registry, bool) {
	return nil, false
}
