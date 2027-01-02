package gembocli

import (
	"net/http"
	"testing"
)

func TestTradingPauseCommands(t *testing.T) {
	f := newFakeAPI(t)
	since := apiNow
	paused := TradingPause{PausedAt: &since, WaitingTrades: 2, WaitingEntries: 1}
	f.onData("GET /v1/trading/pause", http.StatusOK, TradingPause{WaitingTrades: 2})
	f.onData("POST /v1/trading/pause", http.StatusOK, paused)
	f.onData("DELETE /v1/trading/pause", http.StatusOK, TradingPause{})

	r := f.run("", "trading", "status")
	if r.code != 0 {
		t.Fatalf("status: %d\n%s", r.code, r.stderr)
	}
	mustContain(t, "status", r.stdout, "Your trading is not paused", "Waiting trades: 2. Entries by rules: 0.")

	r = f.run("", "trading", "pause")
	if r.code != 0 {
		t.Fatalf("pause: %d\n%s", r.code, r.stderr)
	}
	mustContain(t, "pause", r.stdout, "Your trading is PAUSED", "since 2020-03-01T10:00:00Z",
		"Closing, reducing, stop-losses, exit rules and added margin go on",
		"Waiting trades: 2. Entries by rules: 1.", "gembo -api "+f.srv.URL+" trading resume")

	r = f.run("", "trading", "resume")
	if r.code != 0 {
		t.Fatalf("resume: %d\n%s", r.code, r.stderr)
	}
	mustContain(t, "resume", r.stdout, "Your trading is not paused")
	if got := f.askedFor("DELETE", "/v1/trading/pause"); len(got) != 1 {
		t.Errorf("resume asked %+v", got)
	}
	// Neither command touches the kill switch.
	if got := f.askedFor("POST", "/v1/order-guard"); len(got) != 0 {
		t.Errorf("asked %+v", got)
	}
}

func TestARefusedResumeSaysWhy(t *testing.T) {
	f := newFakeAPI(t)
	f.on("DELETE /v1/trading/pause", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "the database is away")
	})
	r := f.run("", "trading", "resume")
	if r.code != 1 {
		t.Fatalf("exit status %d", r.code)
	}
	mustContain(t, "stderr", r.stderr, "resume:", "the database is away")
}
