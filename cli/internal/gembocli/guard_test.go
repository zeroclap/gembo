package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestGuardShowsModeHaltAndCaps(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", true))

	r := f.run("", "guard")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"mode          live; env ci; published 2026-12-06T09:00:00Z",
		"auto_close on, rebalance off",
		"platform      HALTED since 2026-12-06T09:30:00Z (maintenance, expected back 2026-12-06T11:00:00Z): Back soon.",
		"closes are not held back",
		"your trading  not paused",
		"max_order_notional_usd", "20",
		"max_venue_gross_notional_usd", "100",
		"max_open_positions", "2")
	// What is in use is counted over all users, and no user is shown it.
	mustNotContain(t, "stdout", r.stdout, "IN USE", "realized P&L")
}

func TestGuardSaysWhenYouPausedYourTrading(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, pausedGuard("live", false))
	r := f.run("", "guard")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "platform      not halted",
		"your trading  PAUSED since 2026-12-06T09:15:00Z (gembo trading resume ends it)",
		"nothing that opens or adds to your positions is sent")
}

// totalsData is what the admin API serves of the order guard's totals.
func totalsData() map[string]any {
	g := guardData("live", false)
	return map[string]any{
		"settings": g["settings"], "settings_at": g["settings_at"],
		"usage": map[string]any{
			"open_positions": 1, "venue_gross_notional_usd": map[string]string{"bybit": "40.5", "okx": "40.5"},
			"realized_pnl_today_usd": "-3.2", "unpriced": []string{"okx BTC/USDT:USDT"},
		},
	}
}

func TestGuardTotalsShowWhatIsInUseOverAllUsers(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, totalsData())
	r := f.runAdmin("", "guard", "totals")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"over all users", "mode          live; env ci",
		"max_venue_gross_notional_usd", "100", "bybit 40.5, okx 40.5",
		"max_open_positions", "2",
		"max_daily_realized_loss_usd", "realized P&L today -3.2",
		"unpriced      okx BTC/USDT:USDT",
		"fees and funding are not in it")

	r = f.runAdmin("", "-json", "guard", "totals")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `"open_positions"`)
}

// The trading API has a route of the same name: it has no totals, and that is
// said rather than shown as nothing in use.
func TestGuardTotalsOfAnAPIThatIsNotTheAdminAPI(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	for _, args := range [][]string{{"guard", "totals"}, {"-json", "guard", "totals"}} {
		r := f.runAdmin("", args...)
		wantCode(t, r, 1)
		mustContain(t, "output", r.stdout+r.stderr, "that is the admin API's")
		mustNotContain(t, "stdout", r.stdout, "IN USE")
	}
}

func TestGuardNamesWhatIsNotSet(t *testing.T) {
	f := newFakeAPI(t)
	g := guardData("dry_run", false)
	caps := g["settings"].(map[string]any)["caps"].(map[string]any)
	caps["max_leverage"] = 0
	caps["max_daily_realized_loss_usd"] = "0"
	g["missing_caps"] = []string{"max_leverage", "max_daily_realized_loss_usd"}
	f.onData("GET /v1/order-guard", http.StatusOK, g)

	r := f.run("", "guard")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"dry_run (nothing is sent; what would be is recorded)",
		"platform      not halted",
		"missing caps  max_leverage, max_daily_realized_loss_usd",
		"NOT SET")
}

func TestGuardBeforePositionManagerHasPublishedAnything(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, map[string]any{
		"settings": nil, "settings_at": nil,
		"kill_switch": map[string]any{"halted": false}, "usage": map[string]any{"open_positions": 0},
	})
	r := f.run("", "guard")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "mode          unknown", "limits are unknown")
	mustNotContain(t, "stdout", r.stdout, "mode          live", "mode          off")
}

func TestGuardJSONIsTheAPIsData(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	r := f.run("", "-json", "guard")
	wantCode(t, r, 0)
	var out map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if out["settings"].(map[string]any)["mode"] != "live" {
		t.Errorf("json = %v", out)
	}
}

func TestGuardWithoutADatabaseFailsWithTheAPIsReason(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/order-guard", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "order_guard_unavailable", "the order guard requires a configured database")
	})
	r := f.run("", "guard")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "order_guard_unavailable", "configured database")
}

func positionsAPI(t *testing.T, statuses ...PositionStatus) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	var ps []Position
	for i, s := range statuses {
		ps = append(ps, Position{
			ID: "pos-" + string(rune('a'+i)), Symbol: "BTC/USDT:USDT", Status: s,
			LongExchangeID: "bybit", ShortExchangeID: "okx", UpdatedAt: apiNow,
		})
	}
	f.onData("GET /v1/positions", http.StatusOK, ps)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	f.on("POST /v1/positions/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, Position{ID: r.PathValue("id"), Status: PositionStatusClosing})
	})
	return f
}

func closeCalls(f *fakeAPI) []string {
	var ids []string
	for _, c := range f.asked() {
		if c.Method == http.MethodPost && len(c.Path) > len("/v1/positions/") && c.Path[len(c.Path)-len("/close"):] == "/close" {
			ids = append(ids, c.Path)
		}
	}
	return ids
}

func TestFlattenClosesEveryOpenPositionAfterConfirmation(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen, PositionStatusPartiallyOpen)

	r := f.run("y\n", "flatten")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "pos-a BTC/USDT:USDT: close requested", "pos-b BTC/USDT:USDT: close requested", "0 needing attention")
	mustContain(t, "stderr", r.stderr, "close 2 position(s) on "+f.srv.URL+"?")
	if got := closeCalls(f); len(got) != 2 {
		t.Fatalf("close calls = %v, want 2", got)
	}
	list := f.askedFor("GET", "/v1/positions")[0].Path
	mustContain(t, "list query", list, "status=pending%2Copening%2Copen%2Cpartially_open%2Cclosing")
}

func TestFlattenAsksFirstAndSendsNothingWithoutYes(t *testing.T) {
	for name, stdin := range map[string]string{"no": "n\n", "closed stdin": ""} {
		f := positionsAPI(t, PositionStatusOpen)
		r := f.run(stdin, "flatten")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "not confirmed, nothing was sent")
		if got := closeCalls(f); len(got) != 0 {
			t.Errorf("%s: closes were sent: %v", name, got)
		}
	}
}

func TestFlattenYesNeedsNoQuestion(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen)
	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 0)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if got := closeCalls(f); len(got) != 1 {
		t.Fatalf("close calls = %v", got)
	}
}

func TestFlattenReportsWhatItCouldNotClose(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen, PositionStatusOpening, PositionStatusClosing, PositionStatusPending)

	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"pos-a BTC/USDT:USDT: close requested",
		"pos-b BTC/USDT:USDT: not closable (a opening position cannot be closed yet)",
		"pos-c BTC/USDT:USDT: already closing",
		"pos-d BTC/USDT:USDT: not closable (a pending position cannot be closed yet)",
		"2 needing attention")
	if got := closeCalls(f); len(got) != 1 || got[0] != "/v1/positions/pos-a/close" {
		t.Fatalf("close calls = %v, want only pos-a", got)
	}
}

func TestFlattenKeepsGoingAfterOneCloseFails(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen, PositionStatusOpen, PositionStatusOpen)
	f.on("POST /v1/positions/pos-b/close", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "invalid_status", "position must be 'open'")
	})

	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "pos-a BTC/USDT:USDT: close requested", "pos-b BTC/USDT:USDT: failed", "invalid_status", "pos-c BTC/USDT:USDT: close requested", "1 needing attention")
	if got := closeCalls(f); len(got) != 3 {
		t.Fatalf("close calls = %v, want all three tried", got)
	}
}

func TestFlattenWithNothingOpenSucceeds(t *testing.T) {
	f := positionsAPI(t)
	r := f.run("", "flatten")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "nothing to flatten")
	mustNotContain(t, "stderr", r.stderr, "[y/N]")

	r = f.run("", "-json", "flatten", "-yes")
	wantCode(t, r, 0)
	if got := r.stdout; got != "[]\n" {
		t.Fatalf("json = %q, want []", got)
	}
}

func TestFlattenWhenAllAreAlreadyClosingAsksNothing(t *testing.T) {
	f := positionsAPI(t, PositionStatusClosing)
	r := f.run("", "flatten")
	wantCode(t, r, 0)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	mustContain(t, "stdout", r.stdout, "already closing")
}

func TestFlattenJSONListsEachPosition(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen, PositionStatusOpening)
	r := f.run("", "-json", "flatten", "-yes")
	wantCode(t, r, 1)
	var out []flattenResult
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if len(out) != 2 || out[0].Result != flattenRequested || out[0].Status != PositionStatusOpen ||
		out[1].Result != flattenNotClosable || out[1].Error == "" {
		t.Fatalf("results = %+v", out)
	}
}

func TestFlattenStopsWhenThePositionsCannotBeListed(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "positions_unavailable", "position management requires a configured database")
	})
	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "list positions", "positions_unavailable")
	if got := closeCalls(f); len(got) != 0 {
		t.Fatalf("closes were sent: %v", got)
	}
}
