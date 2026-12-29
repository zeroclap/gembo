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
		"by_close_reason": []any{
			pnlTotal("", "0", "0", "0.02", "-0.02"),
			pnlTotal("normal", "0.1", "0.04", "0.04", "0.1"),
			pnlTotal("target_reached", "0.2", "0.06", "0.06", "0.2"),
		},
		"entry_slippage": []any{
			map[string]any{"venue": "bybit", "legs": 3, "slippage_bp": "0.5"},
			map[string]any{"venue": "okx", "legs": 3, "slippage_bp": "-0.1666666666666667"},
		},
		"entry_spread": []any{
			map[string]any{"strategy": "funding", "positions": 3, "expected_pct": "0.02", "filled_pct": "-0.0133340000500017"},
		},
		"hold_time": map[string]any{"positions": 3, "mean_secs": 16800, "median_secs": 10800, "min_secs": 3600, "max_secs": 36000},
		"hold_by_close_reason": []any{
			map[string]any{"close_reason": "normal", "positions": 1, "mean_secs": 10800, "median_secs": 10800, "min_secs": 10800, "max_secs": 10800},
			map[string]any{"close_reason": "target_reached", "positions": 2, "mean_secs": 19800, "median_secs": 19800, "min_secs": 3600, "max_secs": 36000},
		},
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
	// The figures of a -by are not in the default output, which is what it was.
	mustNotContain(t, "stdout", r.stdout, "By close reason", "Hold time", "Entry slippage", "Entry spread", "Left out")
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

// -by close-reason shows the P&L by why each position closed, and how long they
// were held, and nothing of the other breakdowns (issue #208).
func TestPnLSummaryByCloseReasonShowsTheHoldTimes(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, pnlSummaryData())

	r := f.run("", "pnl", "summary", "-by", "close-reason", "-from", "2026-12-01")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Total:\n", "By close reason:\n", "CLOSE REASON", "target_reached", "(none)",
		"(none) is a position that has no close reason, such as one still held",
		"Hold time of closed positions, from opening to closing (a position is placed in the day it closed):",
		"MEAN", "MEDIAN", "SHORTEST", "LONGEST",
	)
	mustNotContain(t, "stdout", r.stdout, "By day", "By strategy", "By venue", "Entry slippage", "Left out")
	// 16800 s is 4 h 40 m, and the three closed in all; the two that hit the target
	// were held 3600 s to 36000 s.
	var all, target []string
	for _, line := range strings.Split(r.stdout, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "all" {
			all = fields
		} else if len(fields) > 0 && fields[0] == "target_reached" && len(fields) > 6 {
			target = fields
		}
	}
	if strings.Join(all, " ") != "all 3 4h 40m 3h 0m 1h 0m 10h 0m" {
		t.Errorf("the row of all = %q:\n%s", all, r.stdout)
	}
	if strings.Join(target, " ") != "target_reached 2 5h 30m 5h 30m 1h 0m 10h 0m" {
		t.Errorf("the row of target_reached = %q:\n%s", target, r.stdout)
	}
	// The flag is only for the eyes: the same request goes out as without it.
	got := f.askedFor(http.MethodGet, "/v1/pnl/summary")
	if len(got) != 1 || got[0].Path != "/v1/pnl/summary?from=2026-12-01" {
		t.Fatalf("requests = %+v, want the days and nothing of -by", got)
	}
}

func TestPnLSummaryByVenueShowsTheEntryFigures(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, pnlSummaryData())

	r := f.run("", "pnl", "summary", "-by", "venue")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Total:\n", "By venue:\n", "bybit", "okx",
		"Entry slippage by venue, the offer's quote against the average fill, in basis points weighted by what the quotes were worth",
		"(positive is worse than the quote; a position is placed in the day it opened):",
		"SLIPPAGE (BP)",
		"Entry spread, what the offer showed against what the fills gave, in percent, the mean over the positions of a strategy:",
		"FILLED - OFFERED",
	)
	mustNotContain(t, "stdout", r.stdout, "By day", "By strategy", "By close reason", "Hold time", "Left out")
	rows := map[string]string{}
	for _, line := range strings.Split(r.stdout, "\n") {
		if fields := strings.Fields(line); len(fields) == 3 && (fields[0] == "bybit" || fields[0] == "okx") && fields[1] == "3" {
			rows[fields[0]] = fields[2]
		}
	}
	// Rounded to hundredths of a basis point; a negative stays one.
	if rows["bybit"] != "0.50" || rows["okx"] != "-0.17" {
		t.Errorf("slippage rows = %v:\n%s", rows, r.stdout)
	}
	var spread string
	for _, line := range strings.Split(r.stdout, "\n") {
		if fields := strings.Fields(line); len(fields) == 5 && fields[0] == "funding" {
			spread = strings.Join(fields, " ")
		}
	}
	if spread != "funding 3 0.0200 -0.0133 -0.0333" {
		t.Errorf("spread row = %q:\n%s", spread, r.stdout)
	}
}

// A position that cannot be compared is named with why, in the figures it is left
// out of. That does not make the summary one that misses something: the sums
// still count it, and the command exits 0.
func TestPnLSummaryNamesWhatTheFiguresLeaveOut(t *testing.T) {
	data := pnlSummaryData()
	data["entry_left_out"] = []any{map[string]any{"position_id": "pos-7", "reason": "nothing to compare the fills with: no opportunity snapshot was taken at open"}}
	data["hold_left_out"] = []any{map[string]any{"position_id": "pos-8", "reason": "its P&L is incomplete (gembo pnl show says what)"}}
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, data)

	r := f.run("", "pnl", "summary", "-by", "venue")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Left out of the entry figures, each named with why (nothing is estimated in its place):",
		"pos-7  nothing to compare the fills with: no opportunity snapshot was taken at open")
	mustNotContain(t, "stdout", r.stdout, "pos-8")
	if r.stderr != "" {
		t.Errorf("stderr = %q, want nothing", r.stderr)
	}

	r = f.run("", "pnl", "summary", "-by", "close-reason")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Left out of the hold time, each named with why (nothing is estimated in its place):",
		"pos-8  its P&L is incomplete (gembo pnl show says what)")
	mustNotContain(t, "stdout", r.stdout, "pos-7")

	// An incomplete position still fails the command, with or without a -by.
	data["incomplete"] = []string{"pos-3"}
	f.onData("GET /v1/pnl/summary", http.StatusOK, data)
	r = f.run("", "pnl", "summary", "-by", "venue")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Incomplete, counted above but each misses something", "pos-3")
}

// With nothing to compare or measure the figures say so, and do not print empty
// tables.
func TestPnLSummaryByWithNothingToShow(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, map[string]any{
		"total": []any{}, "by_day": []any{}, "by_venue": []any{}, "by_strategy": []any{}, "by_close_reason": []any{},
		"entry_slippage": []any{}, "entry_spread": []any{}, "hold_by_close_reason": []any{},
	})

	r := f.run("", "pnl", "summary", "-by", "venue")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Entry: no position opened in these days could be compared with its offer")
	mustNotContain(t, "stdout", r.stdout, "VENUE", "SLIPPAGE")

	r = f.run("", "pnl", "summary", "-by", "close-reason")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Hold time: no closed position to measure in these days")
	mustNotContain(t, "stdout", r.stdout, "MEDIAN", "(none)")

	// An API that predates the figures answers with none of them.
	f.onData("GET /v1/pnl/summary", http.StatusOK, map[string]any{"total": []any{}})
	r = f.run("", "pnl", "summary", "-by", "close-reason")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Hold time: no closed position to measure in these days")
}

// -json is the whole reply, whatever -by says, and a close reason that is not
// one of those the CLI knows is printed as it came.
func TestPnLSummaryJSONIsWholeWhateverByIs(t *testing.T) {
	data := pnlSummaryData()
	data["hold_by_close_reason"] = []any{map[string]any{"close_reason": "some_new\x1b[31mreason", "positions": 1, "mean_secs": 60, "median_secs": 60, "min_secs": 60, "max_secs": 60}}
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/summary", http.StatusOK, data)

	for _, by := range []string{"", "venue", "close-reason"} {
		args := []string{"-json", "pnl", "summary"}
		if by != "" {
			args = append(args, "-by", by)
		}
		r := f.run("", args...)
		wantCode(t, r, 0)
		var got map[string]any
		if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
			t.Fatalf("-by %q: stdout is not JSON: %v\n%s", by, err, r.stdout)
		}
		for _, key := range []string{"by_day", "by_venue", "by_strategy", "by_close_reason", "entry_slippage", "entry_spread", "hold_time", "hold_by_close_reason"} {
			if _, ok := got[key]; !ok {
				t.Errorf("-by %q: the JSON has no %q:\n%s", by, key, r.stdout)
			}
		}
	}

	// On a terminal an escape sequence of the API's is made harmless.
	r := f.run("", "pnl", "summary", "-by", "close-reason")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "some_new?[31mreason")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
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

// A position with legs in two coins says so under its totals (issue #339).
func TestPnLSaysHowTwoSettleCoinsWereAdded(t *testing.T) {
	report := pnlReportData()
	report["currency"] = "USDC+USDT"
	long := pnlLeg("hyperliquid", "0.002", "0.002", "98000.5", "98100", "0.2", "0.05", "0.04", "0.21")
	long["currency"] = "USDC"
	short := pnlLeg("okx", "0.002", "0.002", "98010", "98105", "-0.1", "0.03", "0.05", "-0.12")
	short["currency"] = "USDT"
	report["long"], report["short"] = long, short
	summary := pnlSummaryData()
	total := pnlTotal("", "0.3", "0.1", "0.12", "0.28")
	total["currency"] = "USDC+USDT"
	summary["total"] = []any{total}
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/pnl", http.StatusOK, report)
	f.onData("GET /v1/pnl/summary", http.StatusOK, summary)

	r := f.run("", "pnl", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "settled in USDC+USDT",
		"long leg in USDC, short leg in USDT; USDC+USDT counts 1 USDC as 1 USDT")
	r = f.run("", "pnl", "summary")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "USDC+USDT counts 1 USDC as 1 USDT")
}
