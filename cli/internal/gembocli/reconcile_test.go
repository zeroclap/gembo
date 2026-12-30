package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func reconcilePart(part, gembo, ledger, diff, tolerance string, within bool) map[string]any {
	return map[string]any{
		"part": part, "gembo": gembo, "ledger": ledger, "difference": diff, "tolerance": tolerance, "within": within,
	}
}

func reconcileLeg(leg, exchange string, rows int, parts ...map[string]any) map[string]any {
	ps := make([]any, len(parts))
	for i, p := range parts {
		ps[i] = p
	}
	return map[string]any{"leg": leg, "exchange_id": exchange, "credential_id": "cred-" + leg, "entries": rows, "parts": ps}
}

func ledgerRow(key, leg, matchedBy, trade, order string) map[string]any {
	return map[string]any{
		"key": key, "type": "TRADE", "symbol": "BTC/USDT:USDT", "currency": "USDT", "change": "-0.1",
		"price_pnl": "0", "funding": "0", "fee": "-0.1", "trade_id": trade, "order_id": order,
		"at": "2026-12-08T10:00:00Z", "matched_by": matchedBy, "leg": leg,
	}
}

// positionReconciliationData is what GET /v1/positions/{id}/reconciliation
// serves for a position whose P&L agrees with both ledgers.
func positionReconciliationData() map[string]any {
	return map[string]any{
		"position_id": "pos-1", "symbol": "BTC/USDT:USDT", "status": "matches", "currency": "USDT",
		"legs": []any{
			reconcileLeg("long", "bybit", 3,
				reconcilePart("price_pnl", "0.3", "0.3", "0", "0.001", true),
				reconcilePart("fees", "-0.2", "-0.2", "0", "0.001", true)),
			reconcileLeg("short", "okx", 2,
				reconcilePart("price_pnl", "-0.2", "-0.2", "0", "0.001", true)),
		},
		"net":         reconcilePart("net", "-0.1", "-0.1", "0", "0.001", true),
		"entries":     []any{ledgerRow("k1", "long", "trade", "t-1", ""), ledgerRow("k2", "short", "order", "", "o-2")},
		"computed_at": "2026-12-08T12:00:00Z",
	}
}

func TestPnLReconcilePrintsTheComparison(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, positionReconciliationData())

	r := f.run("", "pnl", "reconcile", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Position pos-1 against the venues' ledgers",
		"BTC/USDT:USDT, settled in USDT",
		"verdict     matches",
		"a fee paid is negative",
		"PART", "GEMBO", "LEDGER", "DIFFERENCE", "TOLERANCE",
		"price_pnl", "fees", "net",
		"Ledger rows matched to the position: 2 (-entries lists them)",
		"Computed 2026-12-08T12:00:00Z",
	)
	mustNotContain(t, "stdout", r.stdout, "issue ", "OFF", "MATCHED BY")
	if r.stderr != "" {
		t.Errorf("stderr = %q, want nothing", r.stderr)
	}
	got := f.askedFor(http.MethodGet, "/v1/positions/")
	if len(got) != 1 || got[0].Path != "/v1/positions/pos-1/reconciliation" {
		t.Fatalf("requests = %+v", got)
	}
}

func TestPnLReconcileListsTheRowsWhenAsked(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, positionReconciliationData())

	r := f.run("", "pnl", "reconcile", "-entries", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "MATCHED BY", "trade", "order", "t-1", "o-2", "long", "short")
	mustNotContain(t, "stdout", r.stdout, "-entries lists them")
}

func TestPnLReconcileNamesWhatDiffersAndExitsOne(t *testing.T) {
	data := positionReconciliationData()
	data["status"] = "differs"
	data["legs"].([]any)[1].(map[string]any)["parts"] = []any{
		reconcilePart("price_pnl", "-0.2", "-0.7", "0.5", "0.001", false),
	}
	data["net"] = reconcilePart("net", "-0.1", "-0.6", "0.5", "0.001", false)
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, data)

	r := f.run("", "pnl", "reconcile", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "verdict     DIFFERS", "OFF", "0.5") // the report is still printed whole
	mustContain(t, "stderr", r.stderr, "position pos-1 differs from the venues' ledgers beyond the tolerance")
}

func TestPnLReconcileSaysWhyItCannotJudgeAndExitsOne(t *testing.T) {
	data := positionReconciliationData()
	data["status"] = "incomplete"
	data["issues"] = []string{"the bybit ledger of the long leg's account has not been read"}
	data["notes"] = []string{"the long leg paid fees in BNB: they are compared in that currency"}
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, data)

	r := f.run("", "pnl", "reconcile", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"verdict     INCOMPLETE (no verdict can be given)",
		"issue       the bybit ledger of the long leg's account has not been read",
		"note        the long leg paid fees in BNB")
	mustContain(t, "stderr", r.stderr, "position pos-1 cannot be compared with the venues' ledgers yet (1 issue(s))")
}

func TestPnLReconcileCleansTextFromTheAPIAndKeepsTheIDInItsPath(t *testing.T) {
	data := positionReconciliationData()
	data["status"] = "incomplete"
	data["issues"] = []string{"\x1b[31mred\x1b[0m\nline two"}
	data["symbol"] = "BTC\u202e/USDT:USDT"
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, data)

	r := f.run("", "pnl", "reconcile", "../account/credentials")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "issue       ?[31mred?[0m?line two")
	mustNotContain(t, "stdout", r.stdout, "\x1b", "\u202e")
	if got := f.asked(); len(got) != 1 || got[0].Path != "/v1/positions/..%2Faccount%2Fcredentials/reconciliation" {
		t.Fatalf("requests = %+v", got)
	}
}

func TestPnLReconcileAnswersAnError(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions/{id}/reconciliation", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "ledger_unavailable", "reconciliation requires a configured database")
	})
	r := f.run("", "pnl", "reconcile", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "ledger_unavailable")
}

func TestPnLReconcileJSONPrintsTheDataAndNothingElseOnStdout(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, positionReconciliationData())

	r := f.run("", "-json", "pnl", "reconcile", "pos-1")
	wantCode(t, r, 0)
	var got struct {
		PositionID string `json:"position_id"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.PositionID != "pos-1" || got.Status != "matches" {
		t.Errorf("stdout = %q (%v)", r.stdout, err)
	}
}

func accountData(exchange, credential string, judged bool, status, unexplained string) map[string]any {
	a := map[string]any{
		"credential_id": credential, "exchange_id": exchange, "currency": "USDT",
		"equity_change": "102.7877", "position_net": "2.7877", "unowned": "100", "unexplained": unexplained,
		"tolerance": "0.1028", "judged": judged, "status": status,
		"unowned_entries": []any{map[string]any{
			"key": "dep-1", "type": "TRANSFER_IN", "currency": "USDT", "change": "100", "at": "2026-12-08T09:00:00Z",
			"price_pnl": "0", "funding": "0", "fee": "0",
		}},
		"moved": "0", "moved_entries": []any{},
	}
	if status != "incomplete" {
		a["from"] = map[string]any{"taken_at": "2026-12-08T08:00:00Z", "total": "5000"}
		a["to"] = map[string]any{"taken_at": "2026-12-08T20:00:00Z", "total": "5102.7877"}
	}
	return a
}

func equityData() map[string]any {
	return map[string]any{
		"from": "2026-12-08", "to": "2026-12-08",
		"accounts":    []any{accountData("bybit", "cred-long", true, "matches", "0")},
		"positions":   []any{},
		"matching":    1,
		"differing":   0,
		"incomplete":  0,
		"computed_at": "2026-12-09T09:00:00Z",
	}
}

func TestPnLEquityPrintsAccountsAndAsksForTheDays(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, equityData())

	r := f.run("", "pnl", "equity", "-from", "2026-12-08", "-to", "2026-12-08")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Equity against P&L, from 2026-12-08 to 2026-12-08 (UTC days)",
		"equity change = positions' net P&L + moved in or out + what no position owns + unexplained",
		"EQUITY CHANGE", "UNEXPLAINED", "bybit", "cred-long", "102.7877", "2.7877", "100", "matches",
		"from the snapshot of 2026-12-08T08:00:00Z (5000) to the one of 2026-12-08T20:00:00Z (5102.7877)",
		"Positions closed in the period: 1 match their ledger, 0 differ, 0 cannot be judged",
		"Computed 2026-12-09T09:00:00Z",
	)
	mustNotContain(t, "stdout", r.stdout, "TRANSFER_IN", "gembo pnl reconcile ID")
	got := f.askedFor(http.MethodGet, "/v1/pnl/")
	if len(got) != 1 || got[0].Path != "/v1/pnl/reconciliation?from=2026-12-08&to=2026-12-08" {
		t.Fatalf("requests = %+v", got)
	}
}

func TestPnLEquityAsksForNoDaysWhenNoneAreGiven(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, equityData())

	r := f.run("", "pnl", "equity")
	wantCode(t, r, 0)
	got := f.askedFor(http.MethodGet, "/v1/pnl/")
	if len(got) != 1 || got[0].Path != "/v1/pnl/reconciliation" {
		t.Errorf("requests = %+v, want one request with no query", got)
	}
}

func TestPnLEquityListsTheUnownedRowsWhenAsked(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, equityData())

	r := f.run("", "pnl", "equity", "-entries")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Ledger rows of bybit cred-long that no position owns:", "TRANSFER_IN", "dep-1", "100")
}

func TestPnLEquityShowsWhatMoved(t *testing.T) {
	acc := accountData("bybit", "cred-long", true, "matches", "0")
	row := acc["unowned_entries"].([]any)[0].(map[string]any)
	row["kind"], row["movement_id"] = "wallet", "m-1"
	acc["moved"], acc["moved_entries"], acc["unowned"], acc["unowned_entries"] = "100", []any{row}, "0", []any{}
	data := equityData()
	data["accounts"] = []any{acc}
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, data)
	r := f.run("", "pnl", "equity", "-entries")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "MOVED", "Deposits, withdrawals and transfers of bybit cred-long:", "wallet", "dep-1")
	mustNotContain(t, "stdout", r.stdout, "that no position owns:")
}

func TestPnLEquityNamesWhatDoesNotAgreeAndExitsOne(t *testing.T) {
	data := equityData()
	acc := accountData("okx", "cred-short", true, "differs", "-1.5")
	data["accounts"] = []any{data["accounts"].([]any)[0], acc}
	data["positions"] = []any{map[string]any{
		"position_id": "pos-9", "symbol": "ETH/USDT:USDT", "status": "differs", "currency": "USDT",
		"legs": []any{}, "entries": []any{},
		"net": reconcilePart("net", "1", "0.4", "0.6", "0.001", false),
	}}
	data["matching"], data["differing"] = 0, 1
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, data)

	r := f.run("", "pnl", "equity")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "DIFFERS", "-1.5", "pos-9", "ETH/USDT:USDT", "0.6",
		"Positions closed in the period: 0 match their ledger, 1 differ, 0 cannot be judged",
		"gembo pnl reconcile ID")
	mustContain(t, "stderr", r.stderr, "2 account(s) or position(s) do not agree")
}

func TestPnLEquityOfAnAccountWithTooFewSnapshots(t *testing.T) {
	data := equityData()
	acc := accountData("okx", "cred-short", false, "incomplete", "0")
	acc["issues"] = []string{"the period holds fewer than two equity snapshots of this account"}
	data["accounts"] = []any{acc}
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, data)

	r := f.run("", "pnl", "equity")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "INCOMPLETE (no verdict can be given)",
		"okx cred-short: the period holds fewer than two equity snapshots of this account")
	// No amounts are made up for an account that was not compared.
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.Contains(line, "cred-short") && strings.Contains(line, "INCOMPLETE") && strings.Contains(line, "102.7877") {
			t.Errorf("an account with no comparison shows amounts: %q", line)
		}
	}
}

func TestPnLEquityOfNothingSaysSo(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, map[string]any{
		"from": "2026-12-08", "to": "2026-12-08", "accounts": []any{}, "positions": []any{},
		"matching": 0, "differing": 0, "incomplete": 0, "computed_at": "2026-12-09T09:00:00Z",
	})
	r := f.run("", "pnl", "equity")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "No account traded or was recorded in the period.")
}

func TestPnLEquityJSONPrintsTheDataAndNothingElseOnStdout(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, equityData())

	r := f.run("", "-json", "pnl", "equity")
	wantCode(t, r, 0)
	var got struct {
		Matching int `json:"matching"`
		Accounts []struct {
			Status string `json:"status"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Matching != 1 || len(got.Accounts) != 1 || got.Accounts[0].Status != "matches" {
		t.Errorf("stdout = %q (%v)", r.stdout, err)
	}
}

func TestReconcileCommandsCallOnlyTheReconciliationRoutes(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}/reconciliation", http.StatusOK, positionReconciliationData())
	f.onData("GET /v1/pnl/reconciliation", http.StatusOK, equityData())

	f.run("", "pnl", "reconcile", "pos-1")
	f.run("", "pnl", "equity")
	for _, c := range f.asked() {
		if c.Method != http.MethodGet || !strings.Contains(c.Path, "reconciliation") {
			t.Errorf("a reconciliation command asked for %s %s", c.Method, c.Path)
		}
	}
}
