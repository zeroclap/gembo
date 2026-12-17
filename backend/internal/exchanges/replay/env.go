package replay

import "strings"

// DirEnv names the environment variable that points a binary built with the
// e2ereplay tag at a recording that every enabled exchange replays (see
// internal/exchanges/replay_on.go). The e2e-public harness sets it, and a
// production build ignores it.
const DirEnv = "GEMBO_E2E_REPLAY_DIR"

// DirEnvFor names the variable that points one exchange at a recording of its
// own, for a run of several venues at once (issue #238): GEMBO_E2E_REPLAY_DIR_BYBIT
// for bybit. It wins over DirEnv for that exchange.
func DirEnvFor(exchangeID string) string {
	return DirEnv + "_" + strings.ToUpper(exchangeID)
}

// DriftEnv names the variable that lists, comma-separated, the symbols whose
// quote a replay collector moves on every emission (WithDrift, issue #249). The
// e2e-public harness sets it for a run that measures how long a change of a quote
// takes to reach an opportunity; nothing else does, so a replay is as recorded.
const DriftEnv = "GEMBO_E2E_REPLAY_DRIFT"
