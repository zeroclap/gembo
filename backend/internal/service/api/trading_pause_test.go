package api

// A user's pause of their own trading (issue #398, trading_pause.go).

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

const openBody = `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","long_credential_id":"cred-long",
	"short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"price","requested_size":"1000"}`

// wantPaused checks that a request was refused for the user's pause.
func wantPaused(t *testing.T, h *Handler, method, path, body string) {
	t.Helper()
	rec := callGuard(h, method, path, body)
	resp := decodeResponse(t, rec)
	if rec.Code != http.StatusConflict || resp.Error == nil || resp.Error.Code != codeTradingPaused {
		t.Errorf("%s %s: status %d, error %+v, want 409 %s", method, path, rec.Code, resp.Error, codeTradingPaused)
		return
	}
	for _, want := range []string{"you paused your trading at 2026-", "gembo trading resume"} {
		if !strings.Contains(resp.Error.Message, want) {
			t.Errorf("%s %s: %q does not say %q", method, path, resp.Error.Message, want)
		}
	}
}

// pausedAt is a fixed time of a pause.
var pausedAt = time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)

// pausedStore has the signed-in user's trading paused.
func pausedStore() *fakeGuardStore {
	return &fakeGuardStore{paused: map[string]time.Time{"test-user-id": pausedAt}}
}

func TestTradingPauseRoutes(t *testing.T) {
	gs := &fakeGuardStore{waiting: domain.WaitingOpens{Trades: 2, Entries: 1}}
	h, _ := newGuardHandler(gs)

	got := data[tradingPauseView](t, callGuard(h, "GET", "/v1/trading/pause", ""))
	if got.PausedAt != nil || got.WaitingTrades != 2 || got.WaitingEntries != 1 {
		t.Errorf("before a pause %+v", got)
	}
	first := data[tradingPauseView](t, callGuard(h, "POST", "/v1/trading/pause", ""))
	if first.PausedAt == nil || first.WaitingTrades != 2 || first.WaitingEntries != 1 {
		t.Fatalf("paused %+v", first)
	}
	// Again is safe, and keeps the first time.
	again := data[tradingPauseView](t, callGuard(h, "POST", "/v1/trading/pause", ""))
	if again.PausedAt == nil || !again.PausedAt.Equal(*first.PausedAt) {
		t.Errorf("paused again %+v, want %v", again, first.PausedAt)
	}
	if read := data[tradingPauseView](t, callGuard(h, "GET", "/v1/trading/pause", "")); read.PausedAt == nil {
		t.Errorf("read %+v", read)
	}
	resumed := data[tradingPauseView](t, callGuard(h, "DELETE", "/v1/trading/pause", ""))
	if resumed.PausedAt != nil || len(gs.paused) != 0 {
		t.Errorf("resumed %+v, %v", resumed, gs.paused)
	}
	// Resuming with no pause is no error.
	data[tradingPauseView](t, callGuard(h, "DELETE", "/v1/trading/pause", ""))
}

// A paused user's open, arm and increase are refused at once and nothing is made
// of them, not even a refused deal; closing and reducing go on.
func TestAPausedUserIsRefusedWhatOpensAndKeepsWhatCloses(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		for _, path := range []string{"/v1/positions", "/v1/deals"} {
			h, ps := newGuardHandler(pausedStore())
			signals := &fakeSignaler{listeners: 1}
			h.signals = signals
			body := openBody
			if path == "/v1/deals" {
				body = `{"enter":"now",` + openBody[1:]
			}
			wantPaused(t, h, "POST", path, body)
			if len(ps.positions)+len(ps.deals)+len(signals.published) != 0 {
				t.Errorf("%s: something was made of it", path)
			}
		}
	})
	t.Run("arm", func(t *testing.T) {
		h, ps, _, signals := armHandler(t)
		h.guardStore = pausedStore()
		wantPaused(t, h, "POST", "/v1/deals", armBody(t, nil))
		if len(ps.deals)+len(signals.published) != 0 {
			t.Error("something was made of it")
		}
	})
	t.Run("arm with rules", func(t *testing.T) {
		f := newWorkFixture(t)
		f.h.guardStore = pausedStore()
		wantPaused(t, f.h, "POST", "/v1/deals", rulesBody(t, nil))
		if len(f.work.orders) != 0 || len(f.ps.deals) != 0 {
			t.Error("something was made of it")
		}
	})
	t.Run("exit rules are taken", func(t *testing.T) {
		f := newWorkFixture(t)
		f.h.guardStore = pausedStore()
		f.openWorkPosition(nil)
		if rec := callGuard(f.h, "POST", "/v1/work-orders", attachBody(t, nil)); rec.Code != http.StatusCreated {
			t.Errorf("status %d: %s", rec.Code, rec.Body)
		}
	})
	t.Run("size", func(t *testing.T) {
		h, ps := newGuardHandler(pausedStore())
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		openPositionFor(ps)
		wantPaused(t, h, "POST", "/v1/positions/p1/size", `{"action":"increase","delta_base_qty":"0.011"}`)
		if len(signals.published) != 0 {
			t.Error("the increase was asked for")
		}
		rec := callGuard(h, "POST", "/v1/positions/p1/size", `{"action":"reduce","delta_base_qty":"0.011"}`)
		if rec.Code != http.StatusAccepted || len(signals.published) != 1 {
			t.Errorf("a reduction: status %d: %s", rec.Code, rec.Body)
		}
	})
	t.Run("close", func(t *testing.T) {
		h, ps := newGuardHandler(pausedStore())
		signals := &fakeSignaler{listeners: 1}
		h.signals = signals
		openPositionFor(ps)
		rec := callGuard(h, "POST", "/v1/positions/p1/close", "")
		if rec.Code != http.StatusOK || len(signals.published) != 1 {
			t.Errorf("status %d: %s", rec.Code, rec.Body)
		}
	})
}

// The preflight gives the same answer as the open, and one user's pause changes
// nothing for another.
func TestThePreflightSaysThatTradingIsPaused(t *testing.T) {
	preflight := `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx",
		"size_type":"quantity","requested_size":"0.01"}`
	for name, c := range map[string]struct {
		gs      *fakeGuardStore
		canOpen bool
	}{
		"paused":              {pausedStore(), false},
		"another user paused": {&fakeGuardStore{paused: map[string]time.Time{"someone-else": pausedAt}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			h, ps := newGuardHandler(c.gs)
			got := data[openPreflightResponse](t, callGuard(h, "POST", "/v1/positions/preflight-open", preflight))
			said := false
			for _, e := range got.Errors {
				said = said || e.Code == codeTradingPaused
			}
			if got.CanOpen != c.canOpen || said == c.canOpen {
				t.Errorf("can_open %v, errors %+v", got.CanOpen, got.Errors)
			}
			if c.canOpen {
				rec := callGuard(h, "POST", "/v1/positions", openBody)
				if rec.Code != http.StatusCreated || len(ps.positions) != 1 {
					t.Errorf("open: status %d: %s", rec.Code, rec.Body)
				}
			}
		})
	}
}

// A pause that cannot be read refuses, and makes nothing.
func TestAPauseThatCannotBeReadRefusesTheOpen(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{pauseErr: errors.New("the database is away")})
	for _, path := range []string{"/v1/positions", "/v1/positions/preflight-open"} {
		rec := callGuard(h, "POST", path, openBody)
		resp := decodeResponse(t, rec)
		if rec.Code != http.StatusInternalServerError || resp.Error == nil || resp.Error.Message != msgPauseUnread {
			t.Errorf("%s: status %d: %+v", path, rec.Code, resp.Error)
		}
	}
	if len(ps.positions) != 0 {
		t.Error("a position was made")
	}
}

// The pause says how many of the user's positions hold contracts, which it
// leaves open, and says nothing of it when that cannot be told (issue #396).
func TestTradingPauseCountsTheOpenPositionsOfTheUserOnly(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	for id, p := range map[string]struct {
		user   string
		status domain.PositionStatus
	}{
		"open":      {"test-user-id", domain.PositionStatusOpen},
		"partly":    {"test-user-id", domain.PositionStatusPartiallyOpen},
		"closed":    {"test-user-id", domain.PositionStatusClosed},
		"waiting":   {"test-user-id", domain.PositionStatusPending},
		"another's": {"another-user", domain.PositionStatusOpen},
	} {
		ps.positions[id] = &domain.Position{ID: id, UserID: p.user, Status: p.status}
	}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		got := data[tradingPauseView](t, callGuard(h, method, "/v1/trading/pause", ""))
		if got.OpenPositions == nil || *got.OpenPositions != 2 {
			t.Errorf("%s: open positions %v, want 2", method, got.OpenPositions)
		}
	}

	h.positionStore = nil
	rec := callGuard(h, "GET", "/v1/trading/pause", "")
	if got := data[tradingPauseView](t, rec); got.OpenPositions != nil || !strings.Contains(rec.Body.String(), `"open_positions":null`) {
		t.Errorf("with no position store: %s", rec.Body.String())
	}
}
