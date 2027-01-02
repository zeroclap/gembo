package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

var openArgs = []string{"positions", "open", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.002"}

func preflightData(canOpen bool) map[string]any {
	d := map[string]any{
		"symbol": "BTC/USDT:USDT", "long_exchange_id": "bybit", "short_exchange_id": "okx",
		"size_type": "quantity", "requested_size": "0.002", "steps": 1,
		"base_qty_total": "0.002", "order_base_qtys": []string{"0.002"},
		"long":     map[string]any{"exchange_id": "bybit", "price": "98000.5", "contracts_total": "0.002", "notional_total": "196.001"},
		"short":    map[string]any{"exchange_id": "okx", "price": "98010", "contracts_total": "0.002", "notional_total": "196.02"},
		"can_open": canOpen,
		"errors":   []any{},
		"warnings": []any{map[string]any{"code": "margin_mode", "message": "margin mode differs"}},
	}
	if !canOpen {
		d["errors"] = []any{map[string]any{"code": "pre_market", "message": "the contract is not trading", "exchange": "okx"}}
	}
	return d
}

func credentials() []map[string]any {
	return []map[string]any{
		{"id": "cred-bybit", "exchange_id": "bybit", "title": "ci bybit", "api_key": "AKIA****"},
		{"id": "cred-okx", "exchange_id": "okx", "title": "ci okx", "api_key": "okx-****"},
		{"id": "cred-binance", "exchange_id": "binance", "title": "ci binance"},
	}
}

func guardData(mode string, halted bool) map[string]any {
	return map[string]any{
		"settings": map[string]any{
			"env": "ci", "mode": mode,
			"automatic": map[string]bool{"auto_close": true, "rebalance": false},
			"caps": map[string]any{
				"max_order_notional_usd": "20", "max_leg_notional_usd": "50", "max_venue_gross_notional_usd": "100",
				"max_open_positions": 2, "max_leverage": 2, "max_daily_realized_loss_usd": "10",
			},
		},
		"settings_at": "2026-12-06T09:00:00Z",
		"kill_switch": map[string]any{"halted": halted, "reason": "halted by an operator: test", "since": "2026-12-06T09:30:00Z"},
		"halt":        haltNotice(halted), "trading_paused_at": nil,
	}
}

// haltNotice is what a user is told of a halt, nil while trading is on.
func haltNotice(halted bool) map[string]any {
	if !halted {
		return nil
	}
	return map[string]any{
		"kind": "maintenance", "message": "Back soon.", "since": "2026-12-06T09:30:00Z",
		"expected_back": "2026-12-06T11:00:00Z",
	}
}

// pausedGuard is guardData of a user who paused their own trading.
func pausedGuard(mode string, halted bool) map[string]any {
	g := guardData(mode, halted)
	g["trading_paused_at"] = "2026-12-06T09:15:00Z"
	return g
}

// createCalls are the requests that create a position.
func createCalls(f *fakeAPI) []recorded {
	var out []recorded
	for _, c := range f.asked() {
		if c.Method == http.MethodPost && c.Path == "/v1/deals" {
			out = append(out, c)
		}
	}
	return out
}

func openAPI(t *testing.T, mode string, canOpen bool) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/account/credentials", http.StatusOK, credentials())
	f.onData("POST /v1/positions/preflight-open", http.StatusOK, preflightData(canOpen))
	f.onData("GET /v1/order-guard", http.StatusOK, guardData(mode, false))
	f.onData("POST /v1/deals", http.StatusCreated, Position{ID: "pos-1", Status: PositionStatusPending})
	return f
}

// The preflight prints what both books say of the size, and of a portion of it,
// and the warnings about thin ones; they do not change its answer.
func TestPreflightShowsTheBooks(t *testing.T) {
	f := openAPI(t, "live", true)
	data := preflightData(true)
	data["depth"] = fixtureDepth()
	portion := fixtureDepth()
	portion.Quantity = decimalOf("0.001")
	data["portion_depth"] = portion
	data["warnings"] = []any{map[string]any{"code": WarningThinDepth, "message": "okx is thin", "exchange": "okx", "field": "depth"}}
	f.onData("POST /v1/positions/preflight-open", http.StatusOK, data)

	r := f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.002")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"  depth     long bybit: in 0.012% at 61000.6, out 0.013% at 60999.4 (book 0.3s old)",
		"            short okx: in 0.02% at 61019.5, out 0.03% at 61021 (book 0.1s old)",
		"            one portion of 0.001: long in 0.012% at 61000.6, out 0.013% at 60999.4; short in 0.02%",
		"warning   [thin_depth] okx is thin", "can open  yes")

	data["depth"], data["portion_depth"] = nil, nil
	data["depth_issues"] = []DepthIssue{{ExchangeID: "okx", Side: "short", Message: "the book could not be read"}}
	f.onData("POST /v1/positions/preflight-open", http.StatusOK, data)
	r = f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.002")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "  depth     unknown: okx short: the book could not be read")
}

func TestPreflightSendsTheRequestAndShowsTheAnswer(t *testing.T) {
	f := openAPI(t, "live", true)
	r := f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", " Bybit ", "-short", "OKX",
		"-size", "0.002", "-portion", "0.001", "-leverage", "2", "-margin-mode", "isolated", "-margin-capital", "100")
	wantCode(t, r, 0)

	got := f.askedFor("POST", "/v1/positions/preflight-open")
	if len(got) != 1 {
		t.Fatalf("preflight calls = %d", len(got))
	}
	body := decodeBody(t, got[0])
	want := map[string]any{
		"symbol": "BTC/USDT:USDT", "long_exchange_id": "bybit", "short_exchange_id": "okx",
		"size_type": "quantity", "requested_size": "0.002", "portion_size": "0.001",
		"leverage": float64(2), "margin_capital": "100", "margin_mode": "isolated",
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("request %s = %v, want %v", k, body[k], v)
		}
	}
	mustContain(t, "stdout", r.stdout, "BTC/USDT:USDT", "long bybit", "short okx", "98000.5", "warning", "margin mode differs", "can open  yes")
	if n := len(f.asked()); n != 1 {
		t.Errorf("requests = %+v, want only the preflight", f.asked())
	}
	if len(createCalls(f)) != 0 {
		t.Error("preflight created a position")
	}
}

func TestPreflightThatRefusesExitsOneAndListsWhy(t *testing.T) {
	f := openAPI(t, "live", false)
	r := f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.002")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "error", "[pre_market] the contract is not trading (okx)", "can open  no")
}

func TestPreflightJSONPrintsTheDataAndNothingElse(t *testing.T) {
	f := openAPI(t, "live", true)
	r := f.run("", "-json", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.002")
	wantCode(t, r, 0)
	var out map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if out["can_open"] != true || out["base_qty_total"] != "0.002" {
		t.Errorf("json = %v", out)
	}
}

func TestOpenCreatesThePositionWhenConfirmed(t *testing.T) {
	for _, answer := range []string{"y\n", "YES\n", " yes \n"} {
		f := openAPI(t, "live", true)
		r := f.run(answer, append(openArgs, "-leverage", "2", "-portion", "0.001", "-price-max", "99000",
			"-slippage", "0.1", "-target-spread", "0.3", "-stop-loss-spread", "1.2", "-max-hold", "90m")...)
		wantCode(t, r, 0)

		create := createCalls(f)
		if len(create) != 1 {
			t.Fatalf("answer %q: create calls = %d, want 1", answer, len(create))
		}
		body := decodeBody(t, create[0])
		want := map[string]any{
			"enter":  "now",
			"symbol": "BTC/USDT:USDT", "long_exchange_id": "bybit", "long_credential_id": "cred-bybit",
			"short_exchange_id": "okx", "short_credential_id": "cred-okx",
			"size_type": "quantity", "requested_size": "0.002", "portion_size": "0.001",
			"price_max": "99000", "max_impact_pct": "0.1", "leverage": float64(2),
			"target_spread_pct": "0.3", "stop_loss_spread_pct": "1.2", "max_hold_duration": float64(5400),
		}
		for k, v := range want {
			if body[k] != v {
				t.Errorf("answer %q: create %s = %v, want %v", answer, k, body[k], v)
			}
		}
		mustContain(t, "stdout", r.stdout, "ci bybit", "ci okx", "mode live, not halted, your trading not paused", "Created position pos-1 (pending)", "gembo -api "+f.srv.URL+" positions show pos-1")
		mustContain(t, "stderr", r.stderr, "Create this position on "+f.srv.URL+"?")
	}
}

func TestOpenWithoutAnAnswerCreatesNothing(t *testing.T) {
	for name, stdin := range map[string]string{"no": "n\n", "empty line": "\n", "closed stdin": "", "something else": "sure\n", "yes later": "maybe\nyes\n"} {
		f := openAPI(t, "live", true)
		r := f.run(stdin, openArgs...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "not confirmed, nothing was sent")
		if len(createCalls(f)) != 0 {
			t.Errorf("%s: a position was created", name)
		}
	}
}

func TestOpenYesSkipsTheQuestion(t *testing.T) {
	f := openAPI(t, "live", true)
	r := f.run("", append(openArgs, "-yes")...)
	wantCode(t, r, 0)
	mustNotContain(t, "stderr", r.stderr, "Create this position")
	mustContain(t, "stdout", r.stdout, "Created position pos-1")
}

func TestOpenJSONPrintsPreflightAndPosition(t *testing.T) {
	f := openAPI(t, "live", true)
	r := f.run("", append([]string{"-json"}, append(openArgs, "-yes")...)...)
	wantCode(t, r, 0)
	var out struct {
		Preflight map[string]any `json:"preflight"`
		Position  map[string]any `json:"position"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if out.Preflight["can_open"] != true || out.Position["id"] != "pos-1" {
		t.Errorf("json = %+v", out)
	}
}

func TestOpenDoesNotCreateWhenThePreflightRefuses(t *testing.T) {
	f := openAPI(t, "live", false)
	r := f.run("y\n", openArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "can open  no", "pre_market")
	mustContain(t, "stderr", r.stderr, "nothing was created")
	mustNotContain(t, "stderr", r.stderr, "Create this position")
	if len(createCalls(f)) != 0 {
		t.Fatal("a position was created although the preflight refused")
	}

	r = f.run("", append([]string{"-json"}, append(openArgs, "-yes")...)...)
	wantCode(t, r, 1)
	var out map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out["position"] != nil {
		t.Fatalf("json = %s (%v)", r.stdout, err)
	}
}

// The max impact goes to the preflight, so that "can open" is judged with it, and
// to the create, under either of its names (issue #177).
func TestOpenSendsTheMaxImpact(t *testing.T) {
	for _, flag := range []string{"-max-impact", "-slippage"} {
		f := openAPI(t, "live", true)
		wantCode(t, f.run("", append(openArgs, flag, "0.25", "-yes")...), 0)

		for name, calls := range map[string][]recorded{
			"preflight": f.askedFor("POST", "/v1/positions/preflight-open"), "create": createCalls(f),
		} {
			if len(calls) != 1 {
				t.Fatalf("%s: %s calls = %d", flag, name, len(calls))
			}
			body := decodeBody(t, calls[0])
			if _, older := body["slippage_pct"]; older || body["max_impact_pct"] != "0.25" {
				t.Errorf("%s: %s request %v", flag, name, body)
			}
		}
	}

	f := openAPI(t, "live", true)
	wantCode(t, f.run("", append(openArgs, "-yes")...), 0)
	if body := decodeBody(t, createCalls(f)[0]); body["max_impact_pct"] != nil {
		t.Errorf("no limit asked for, create request %v", body)
	}

	f = openAPI(t, "live", true)
	wantCode(t, f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx",
		"-size", "0.002", "-max-impact", "0.5"), 0)
	if body := decodeBody(t, f.askedFor("POST", "/v1/positions/preflight-open")[0]); body["max_impact_pct"] != "0.5" {
		t.Errorf("preflight request %v", body)
	}
}

// A limit that is not one is refused before anything is asked.
func TestOpenRefusesAMaxImpactThatIsNotOne(t *testing.T) {
	for _, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"-max-impact", "0"}, "not a positive number"},
		{[]string{"-max-impact", "-1"}, "not a positive number"},
		{[]string{"-slippage", "0"}, "not a positive number"},
		{[]string{"-max-impact", "thin"}, "not a positive number"},
		{[]string{"-max-impact", "1", "-slippage", "1"}, "one limit"},
	} {
		f := openAPI(t, "live", true)
		r := f.run("", append(openArgs, append(tc.args, "-yes")...)...)
		if r.code == 0 {
			t.Errorf("%v: exit status 0", tc.args)
		}
		mustContain(t, "stderr", r.stderr, tc.says)
		if n := len(f.asked()); n != 0 {
			t.Errorf("%v: %d requests, want none", tc.args, n)
		}
	}
}

func TestOpenSaysWhenNothingWillBeSent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fakeAPI)
		want  string
	}{
		{"dry run", func(f *fakeAPI) { f.onData("GET /v1/order-guard", 200, guardData("dry_run", false)) }, "mode is dry_run, so nothing will be sent"},
		{"off", func(f *fakeAPI) { f.onData("GET /v1/order-guard", 200, guardData("off", false)) }, "mode is off, so nothing will be sent"},
		{"halted", func(f *fakeAPI) { f.onData("GET /v1/order-guard", 200, guardData("live", true)) },
			"this will not be opened: the platform is halted since 2026-12-06T09:30:00Z (maintenance, expected back 2026-12-06T11:00:00Z): Back soon."},
		{"paused", func(f *fakeAPI) { f.onData("GET /v1/order-guard", 200, pausedGuard("live", false)) },
			"this will not be opened: you paused your own trading at 2026-12-06T09:15:00Z"},
		{"both", func(f *fakeAPI) { f.onData("GET /v1/order-guard", 200, pausedGuard("live", true)) },
			"you paused your own trading at 2026-12-06T09:15:00Z, and the platform is halted since 2026-12-06T09:30:00Z"},
		{"no settings", func(f *fakeAPI) {
			f.onData("GET /v1/order-guard", 200, map[string]any{"settings": nil, "kill_switch": map[string]any{}, "usage": map[string]any{}})
		}, "has not published its settings"},
		{"missing caps", func(f *fakeAPI) {
			g := guardData("live", false)
			g["missing_caps"] = []string{"max_leverage"}
			f.onData("GET /v1/order-guard", 200, g)
		}, "caps are not set (max_leverage)"},
		{"unreadable", func(f *fakeAPI) {
			f.on("GET /v1/order-guard", func(w http.ResponseWriter, _ *http.Request) {
				fail(w, http.StatusServiceUnavailable, "order_guard_unavailable", "needs a database")
			})
		}, "could not be read"},
	} {
		f := openAPI(t, "live", true)
		tc.setup(f)
		r := f.run("n\n", openArgs...)
		mustContain(t, tc.name+" stdout", r.stdout, tc.want)
	}
}

func TestOpenNeedsAnUnambiguousAccountForEachLeg(t *testing.T) {
	f := openAPI(t, "live", true)
	f.onData("GET /v1/account/credentials", http.StatusOK, append(credentials(),
		map[string]any{"id": "cred-bybit-2", "exchange_id": "bybit", "title": "second bybit"}))

	r := f.run("y\n", openArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "more than one credential is stored for bybit", "-long-credential", "cred-bybit", "cred-bybit-2")
	if len(f.askedFor("POST", "/v1/deals")) != 0 {
		t.Fatal("something was sent although the account was ambiguous")
	}

	r = f.run("y\n", append(openArgs, "-long-credential", "cred-bybit-2")...)
	wantCode(t, r, 0)
	calls := createCalls(f)
	if len(calls) != 1 {
		t.Fatalf("create calls = %d, want 1", len(calls))
	}
	if body := decodeBody(t, calls[0]); body["long_credential_id"] != "cred-bybit-2" {
		t.Errorf("long credential = %v, want the one named", body["long_credential_id"])
	}
}

func TestOpenRefusesACredentialOfAnotherExchangeOrNoneStored(t *testing.T) {
	f := openAPI(t, "live", true)
	r := f.run("y\n", append(openArgs, "-long-credential", "cred-okx")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "is a okx credential, not bybit")

	r = f.run("y\n", append(openArgs, "-short-credential", "nope")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not one of your stored credentials")

	f.onData("GET /v1/account/credentials", http.StatusOK, []any{})
	r = f.run("y\n", openArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "no credential is stored for bybit")

	for _, c := range f.asked() {
		if c.Path == "/v1/positions/preflight-open" || (c.Method == "POST" && c.Path == "/v1/deals") {
			t.Fatalf("%s %s was sent although no account could be chosen", c.Method, c.Path)
		}
	}
}

func TestOpenNeverReadsASecretOfACredential(t *testing.T) {
	f := openAPI(t, "live", true)
	f.onData("GET /v1/account/credentials", http.StatusOK, []map[string]any{
		{"id": "cred-bybit", "exchange_id": "bybit", "title": "ci bybit", "api_key": "SECRETKEY-1", "api_secret": "SECRET-2"},
		{"id": "cred-okx", "exchange_id": "okx", "title": "ci okx", "passphrase": "SECRET-3"},
	})
	r := f.run("", append(openArgs, "-yes")...)
	wantCode(t, r, 0)
	mustNotContain(t, "output", r.stdout+r.stderr, "SECRET")
}

func TestListFiltersAndTabulates(t *testing.T) {
	f := newFakeAPI(t)
	opened := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	f.onData("GET /v1/positions", http.StatusOK, []Position{
		{ID: "pos-1", Symbol: "BTC/USDT:USDT", Status: PositionStatusOpen, ArbitrageType: "funding",
			LongExchangeID: "bybit", ShortExchangeID: "okx", LongFilledBaseQty: decimal.RequireFromString("0.002"),
			ShortFilledBaseQty: decimal.RequireFromString("0.002"), CreatedAt: opened},
	})

	r := f.run("", "positions", "list", "-status", "open, partially_open", "-symbol", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "ID", "pos-1", "open", "funding", "bybit", "okx", "0.002/0.002", "2026-12-06T09:00:00Z")
	got := f.askedFor("GET", "/v1/positions")
	if len(got) != 1 || !strings.Contains(got[0].Path, "status=open%2Cpartially_open") || !strings.Contains(got[0].Path, "symbol=BTC%2FUSDT%3AUSDT") {
		t.Fatalf("query = %+v", got)
	}
}

func TestListWithNothingSaysSoAndJSONPrintsAnEmptyList(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, []any{})
	r := f.run("", "positions", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "no positions")

	r = f.run("", "-json", "positions", "list")
	wantCode(t, r, 0)
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("json = %q, want []", r.stdout)
	}
}

func TestShowPrintsThePositionAndItsOrders(t *testing.T) {
	f := newFakeAPI(t)
	created := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	f.onData("GET /v1/positions/pos-1", http.StatusOK, Position{
		ID: "pos-1", Symbol: "BTC/USDT:USDT", Status: PositionStatusFailed, ArbitrageType: "funding",
		StopReason: "order_guard", ErrorMessage: "order guard refused\x1b[31m (max_leverage)",
		MaxImpactPct: decimal.RequireFromString("0.5"), LongExitImpactPct: decimal.NewNullDecimal(decimal.RequireFromString("0.012")),
		LongExchangeID: "bybit", ShortExchangeID: "okx", LongCredentialID: "cred-bybit", ShortCredentialID: "cred-okx",
		TotalFundingPnL: decimal.RequireFromString("0.12"), CreatedAt: created,
	})
	f.onData("GET /v1/positions/pos-1/orders", http.StatusOK, []ExchangeOrder{
		{Leg: "long", Action: "open", Side: "buy", ExchangeID: "bybit", Status: "failed",
			RequestedBaseQty: decimal.RequireFromString("0.002"), CreatedAt: created},
	})

	r := f.run("", "positions", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Position pos-1", "failed", "order_guard", "max_leverage", "0.12", "cred-bybit",
		"Orders:", "long", "open", "buy", "0/0.002", "not net of fees",
		"max impact  0.5% on each open order; closing, as the books showed at the open: long 0.012%, short unknown")
	mustNotContain(t, "stdout", r.stdout, "\x1b")

	r = f.run("", "-json", "positions", "show", "pos-1")
	wantCode(t, r, 0)
	var out struct {
		Position map[string]any   `json:"position"`
		Orders   []map[string]any `json:"orders"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Position["id"] != "pos-1" || len(out.Orders) != 1 {
		t.Fatalf("json = %s (%v)", r.stdout, err)
	}
}

func TestShowOfAMissingPositionFails(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions/{id}", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "position not found")
	})
	r := f.run("", "positions", "show", "nope")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not_found", "position not found")
}

func TestCloseAsksAndSaysItIsOnlyRequested(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	f.onData("POST /v1/positions/pos-1/close", http.StatusOK, Position{ID: "pos-1", Status: PositionStatusClosing})
	r := f.run("", "positions", "close", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Close requested for position pos-1", "now closing")
	mustNotContain(t, "stdout", r.stdout, "Closed position")
	if got := f.askedFor("POST", "/v1/positions/pos-1/close"); len(got) != 1 {
		t.Fatalf("close calls = %d", len(got))
	}

	f.on("POST /v1/positions/pos-2/close", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "invalid_status", "position must be 'open' or 'partially_open' to close, current: pending")
	})
	r = f.run("", "positions", "close", "pos-2")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "invalid_status", "HTTP 409")
}
