package api

// The gembo commands of a user's pause of their own trading (issue #398), run as
// the built CLI against the real handlers.

import (
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLITradingPause(t *testing.T) {
	gs := &fakeGuardStore{waiting: domain.WaitingOpens{Trades: 2, Entries: 1}}
	h, ps := newGuardHandler(gs)
	signals := &fakeSignaler{listeners: 1}
	h.signals = signals
	openPositionFor(ps)
	srv := gemboServer(t, h)
	cli := func(args ...string) cliRun {
		t.Helper()
		return runGembo(t, srv.URL, "", args...)
	}
	preflight := []string{"positions", "preflight", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.01"}
	increase := []string{"positions", "increase", "-yes", "p1", "0.011"}

	cli("trading", "status").want(t, 0, "Your trading is not paused", "Waiting trades: 2. Entries by rules: 1.")
	cli("trading", "pause").want(t, 0, "Your trading is PAUSED", "trading resume")
	status := oneJSON[tradingPauseView](t, cli("-json", "trading", "status"))
	if status.PausedAt == nil || status.WaitingTrades != 2 || status.WaitingEntries != 1 {
		t.Errorf("status = %+v", status)
	}

	// What opens is refused before it is sent and in the refusal; a close is not.
	cli(preflight...).want(t, 1, codeTradingPaused, "you paused your trading")
	cli(increase...).want(t, 1, codeTradingPaused, "gembo trading resume")
	if len(signals.published) != 0 {
		t.Errorf("%d requests reached position-manager", len(signals.published))
	}
	cli("positions", "close", "p1").want(t, 0)
	if len(signals.published) != 1 {
		t.Errorf("%d requests reached position-manager, want the close", len(signals.published))
	}

	cli("trading", "resume").want(t, 0, "Your trading is not paused")
	cli(preflight...).want(t, 0)
}
