package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func pnlLeg(exchange, opened, closed, entry, exit, price, funding, fees, net string) map[string]any {
	return map[string]any{
		"exchange_id": exchange, "opened_base_qty": opened, "closed_base_qty": closed,
		"entry_price": entry, "exit_price": exit,
		"price_pnl": price, "funding": funding, "fees": fees, "net": net,
	}
}

func pnlFill(id, tradeID, leg, action, exchange, side, orderID string) map[string]any {
	f := map[string]any{
		"id": id, "position_id": "pos-1", "exchange_id": exchange, "trade_id": tradeID,
		"symbol": "BTC/USDT:USDT", "side": side, "leg": leg, "action": action,
		"price": "98000.5", "qty": "0.002", "contract_size": "1",
		"fee_cost": "0.01", "fee_currency": "USDT", "liquidity": "taker",
		"filled_at": "2026-12-08T10:00:00Z",
	}
	if orderID != "" {
		f["order_id"] = orderID
	}
	return f
}

// pnlReportData is what GET /v1/positions/{id}/pnl serves for a closed funding
// position whose P&L is whole.
func pnlReportData() map[string]any {
	return map[string]any{
		"position_id": "pos-1", "symbol": "BTC/USDT:USDT", "strategy": "funding", "status": "closed",
		"currency":  "USDT",
		"long":      pnlLeg("bybit", "0.002", "0.002", "98000.5", "98100", "0.2", "0.05", "0.04", "0.21"),
		"short":     pnlLeg("okx", "0.002", "0.002", "98010", "98105", "-0.1", "0.03", "0.05", "-0.12"),
		"price_pnl": "0.1", "funding": "0.08", "fees": "0.09", "net": "0.09",
		"complete": true,
		"expected": map[string]any{
			"entry_spread_pct": "0.12", "filled_entry_spread_pct": "0.09",
			"long":                map[string]any{"expected_price": "98000", "filled_price": "98000.5", "slippage_pct": "0.0005", "slippage_cost": "0.001"},
			"short":               map[string]any{"expected_price": "98015", "filled_price": "98010", "slippage_pct": "0.0051", "slippage_cost": "0.01"},
			"funding":             "0.07",
			"funding_settlements": 2, "funding_recorded": 2,
			"fees": "0.08",
		},
		"entries": []any{},
		"fills": []any{
			pnlFill("f-1", "t-1", "long", "open", "bybit", "buy", "ord-1"),
			pnlFill("f-2", "t-2", "short", "close", "okx", "buy", ""),
		},
		"computed_at": "2026-12-08T12:00:00Z",
	}
}

func TestPnLShowPrintsTheReport(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, pnlReportData())

	r := f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"P&L of position pos-1",
		"BTC/USDT:USDT (funding arbitrage, closed), settled in USDT",
		"price P&L   0.1\n", "funding     0.08\n", "fees        0.09 (paid)\n", "net         0.09\n",
		"complete    yes",
		"98000.5", "98105", "-0.12",
		"Expected at open, against what was filled:",
		"entry spread    expected 0.12%, filled 0.09%",
		"funding         expected 0.07 over 2 settlement(s); 2 payment(s) recorded",
		"Fills: 2 stored (-fills lists them)",
		"Computed 2026-12-08T12:00:00Z",
	)
	mustNotContain(t, "stdout", r.stdout, "TRADE ID", "issue")
	if r.stderr != "" {
		t.Errorf("stderr = %q, want nothing", r.stderr)
	}
	got := f.askedFor(http.MethodGet, "/v1/positions/")
	if len(got) != 1 || got[0].Path != "/v1/positions/pos-1/pnl" {
		t.Fatalf("requests = %+v, want one GET /v1/positions/pos-1/pnl", got)
	}
	if got[0].Auth != "Bearer "+testToken {
		t.Errorf("Authorization = %q", got[0].Auth)
	}
}

// A position opened with a max impact also shows what the books predicted right
// before each open order, beside what was filled (issue #177).
func TestPnLShowPrintsThePredictedPrices(t *testing.T) {
	f := newFakeAPI(t)
	data := pnlReportData()
	data["predicted"] = map[string]any{
		"long": map[string]any{"base_qty": "0.002", "quoted_price": "98000", "predicted_price": "98000.4", "filled_price": "98000.5"},
	}
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)

	r := f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Books at each open order, against what it filled:",
		"long  quoted 98000, predicted 98000.4, filled 98000.5 (of 0.002 base)",
		"short no order with both a book and a fill",
	)

	delete(data, "predicted")
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)
	r = f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	mustNotContain(t, "stdout", r.stdout, "Books at each open order")
}

func TestPnLShowListsTheFillsWhenAsked(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, pnlReportData())

	r := f.run("", "pnl", "show", "-fills", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Fills:\n", "TRADE ID", "t-1", "t-2", "0.01 USDT")
	mustNotContain(t, "stdout", r.stdout, "-fills lists them")

	// A fill of an order Gembo sent says so, and one it did not send says that.
	sent := map[string]string{}
	for _, line := range strings.Split(r.stdout, "\n") {
		fields := strings.Fields(line)
		for _, trade := range []string{"t-1", "t-2"} {
			if len(fields) > 2 && fields[len(fields)-1] == trade {
				sent[trade] = fields[len(fields)-2]
			}
		}
	}
	if sent["t-1"] != "yes" || sent["t-2"] != "no" {
		t.Errorf("sent by Gembo = %v, want t-1 yes and t-2 no:\n%s", sent, r.stdout)
	}
}

func TestPnLShowSaysAnIncompleteReportIsAndExitsOne(t *testing.T) {
	data := pnlReportData()
	data["complete"] = false
	data["issues"] = []string{"no fill was found for order 7", "a fee in BNB has no recorded price"}
	data["short"].(map[string]any)["unconverted_fees"] = map[string]string{"BNB": "0.0003"}
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)

	r := f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"complete    NO",
		"issue       no fill was found for order 7",
		"issue       a fee in BNB has no recorded price",
		"not in the fees above (no recorded price to convert them): short leg, 0.0003 BNB",
		"net         0.09", // the report is still printed whole
	)
	mustContain(t, "stderr", r.stderr, "position pos-1 is incomplete (2 issue(s))")
}

func TestPnLShowJSONPrintsTheDataAndNothingElseOnStdout(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, pnlReportData())

	r := f.run("", "-json", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	var got struct {
		PositionID string `json:"position_id"`
		Net        string `json:"net"`
		Fills      []any  `json:"fills"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if got.PositionID != "pos-1" || got.Net != "0.09" || len(got.Fills) != 2 {
		t.Errorf("data = %+v", got)
	}
	if r.stderr != "" {
		t.Errorf("stderr = %q, want nothing", r.stderr)
	}

	// An incomplete report is still data on stdout, and still a failure.
	data := pnlReportData()
	data["complete"] = false
	data["issues"] = []string{"a fill is missing"}
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)
	r = f.run("", "-json", "pnl", "show", "pos-1")
	wantCode(t, r, 1)
	if !json.Valid([]byte(r.stdout)) {
		t.Errorf("stdout is not JSON:\n%s", r.stdout)
	}
	mustContain(t, "stderr", r.stderr, "incomplete")
}

func TestPnLShowSaysWhenThereIsNothingToCompareWith(t *testing.T) {
	data := pnlReportData()
	delete(data, "expected")
	data["expected_note"] = "the position has no opportunity snapshot"
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)

	r := f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Expected at open: nothing to compare with (the position has no opportunity snapshot)")

	// A snapshot with no funding rates still compares the rest.
	data = pnlReportData()
	delete(data["expected"].(map[string]any), "funding")
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)
	r = f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "the snapshot holds no funding rates; 2 of 2 expected payment(s) recorded", "entry spread")
}

func TestPnLShowCleansTextFromTheAPI(t *testing.T) {
	data := pnlReportData()
	data["complete"] = false
	data["issues"] = []string{"\x1b[31mred\x1b[0m\nline two"}
	data["symbol"] = "BTC\u202e/USDT:USDT"
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, data)

	r := f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "issue       ?[31mred?[0m?line two")
	mustNotContain(t, "stdout", r.stdout, "\x1b", "\u202e")
}

func TestPnLShowAnswersAnErrorAndKeepsTheIDInItsPath(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions/{id}/pnl", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "position "+r.PathValue("id")+" not found")
	})
	r := f.run("", "pnl", "show", "../account/credentials")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not_found", "position ../account/credentials not found")
	got := f.asked()
	if len(got) != 1 || got[0].Path != "/v1/positions/..%2Faccount%2Fcredentials/pnl" {
		t.Fatalf("requests = %+v", got)
	}

	f.on("GET /v1/positions/{id}/pnl", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "pnl_unavailable", "P&L requires a configured database")
	})
	r = f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "pnl_unavailable")
}

func pnlTotal(key, price, funding, fees, net string) map[string]any {
	t := map[string]any{"currency": "USDT", "price_pnl": price, "funding": funding, "fees": fees, "net": net}
	if key != "" {
		t["key"] = key
	}
	return t
}

func pnlSummaryData() map[string]any {
	return map[string]any{
		"from": "2026-12-01", "to": "2026-12-09",
		"total":       []any{pnlTotal("", "0.3", "0.1", "0.12", "0.28")},
		"by_day":      []any{pnlTotal("2026-12-07", "0.2", "0", "0.07", "0.13"), pnlTotal("2026-12-08", "0.1", "0.1", "0.05", "0.15")},
		"by_venue":    []any{pnlTotal("bybit", "0.25", "0.06", "0.06", "0.25"), pnlTotal("okx", "0.05", "0.04", "0.06", "0.03")},
		"by_strategy": []any{pnlTotal("funding", "0.3", "0.1", "0.12", "0.28")},
	}
}

func TestPnLSummaryPrintsTheTotalsAndAsksForTheDays(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, pnlSummaryData())

	r := f.run("", "pnl", "summary", "-from", "2026-12-01", "-to", "2026-12-09")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Realized P&L, from 2026-12-01 to 2026-12-09",
		"Total:\n", "By day:\n", "By venue:\n", "By strategy:\n",
		"DAY", "VENUE", "STRATEGY", "CURRENCY", "FEES (PAID)",
		"2026-12-07", "bybit", "okx", "funding",
	)
	mustNotContain(t, "stdout", r.stdout, "Incomplete", "Not computed")
	if r.stderr != "" {
		t.Errorf("stderr = %q, want nothing", r.stderr)
	}
	// A zero is a number here, not an unset value.
	var zeroFunding bool
	for _, line := range strings.Split(r.stdout, "\n") {
		if fields := strings.Fields(line); len(fields) == 6 && fields[0] == "2026-12-07" {
			zeroFunding = fields[3] == "0"
		}
	}
	if !zeroFunding {
		t.Errorf("a day with no funding does not show 0:\n%s", r.stdout)
	}
	got := f.askedFor(http.MethodGet, "/v1/pnl/summary")
	if len(got) != 1 || got[0].Path != "/v1/pnl/summary?from=2026-12-01&to=2026-12-09" {
		t.Fatalf("requests = %+v", got)
	}
}

func TestPnLSummaryAsksForNoDaysWhenNoneAreGiven(t *testing.T) {
	data := pnlSummaryData()
	delete(data, "from")
	delete(data, "to")
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, data)

	r := f.run("", "pnl", "summary")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Realized P&L, all days")
	got := f.askedFor(http.MethodGet, "/v1/pnl/summary")
	if len(got) != 1 || got[0].Path != "/v1/pnl/summary" {
		t.Fatalf("requests = %+v, want one request with no query", got)
	}
}

func TestPnLSummaryNamesWhatItLeavesOutAndExitsOne(t *testing.T) {
	data := pnlSummaryData()
	data["incomplete"] = []string{"pos-3", "pos-9"}
	data["not_computed"] = []string{"pos-4"}
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, data)

	r := f.run("", "pnl", "summary")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"Incomplete, counted above but each misses something (gembo pnl show ID says what): pos-3, pos-9",
		"Not computed, closed with no stored P&L so counted nowhere",
		"pos-4",
		"Total:\n", // still printed whole
	)
	mustContain(t, "stderr", r.stderr, "2 incomplete position(s), 1 without a stored P&L")

	// Only the position that has no P&L at all makes it fail the same way.
	delete(data, "incomplete")
	f.onData("GET /v1/pnl/summary", http.StatusOK, data)
	r = f.run("", "-json", "pnl", "summary")
	wantCode(t, r, 1)
	if !json.Valid([]byte(r.stdout)) {
		t.Errorf("stdout is not JSON:\n%s", r.stdout)
	}
}

func TestPnLSummaryOfNothingSaysSo(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, map[string]any{
		"from": "2026-12-01", "total": []any{}, "by_day": []any{}, "by_venue": []any{}, "by_strategy": []any{},
	})

	r := f.run("", "pnl", "summary", "-from", "2026-12-01")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Realized P&L, from 2026-12-01", "no P&L recorded")
	mustNotContain(t, "stdout", r.stdout, "By day")
}

func TestPnLRecomputeSaysWhatItStored(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("POST /v1/pnl/recompute", http.StatusOK, map[string]any{"recomputed": 3, "incomplete": []string{"pos-2"}})

	r := f.run("", "pnl", "recompute")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Computed the P&L of 3 position(s) again from the stored fills and funding payments; no venue was asked.",
		"Still incomplete, each misses something (gembo pnl show ID says what): pos-2")
	got := f.asked()
	if len(got) != 1 || got[0].Method != http.MethodPost || got[0].Path != "/v1/pnl/recompute" || got[0].Body != "" {
		t.Fatalf("requests = %+v, want one bodiless POST /v1/pnl/recompute", got)
	}

	f.onData("POST /v1/pnl/recompute", http.StatusOK, map[string]any{"recomputed": 0, "incomplete": []string{}})
	r = f.run("", "pnl", "recompute")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Computed the P&L of 0 position(s)")
	mustNotContain(t, "stdout", r.stdout, "Still incomplete")

	r = f.run("", "-json", "pnl", "recompute")
	wantCode(t, r, 0)
	if !json.Valid([]byte(r.stdout)) {
		t.Errorf("stdout is not JSON:\n%s", r.stdout)
	}
}

func TestPnLCommandsCallOnlyThePnLRoutes(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, pnlReportData())
	f.onData("GET /v1/pnl/summary", http.StatusOK, pnlSummaryData())
	f.onData("POST /v1/pnl/recompute", http.StatusOK, map[string]any{"recomputed": 0, "incomplete": []string{}})

	f.run("", "pnl", "show", "pos-1")
	f.run("", "pnl", "summary")
	f.run("", "pnl", "recompute")
	for _, c := range f.asked() {
		if !strings.Contains(c.Path, "pnl") {
			t.Errorf("a P&L command asked for %s %s", c.Method, c.Path)
		}
	}
}
