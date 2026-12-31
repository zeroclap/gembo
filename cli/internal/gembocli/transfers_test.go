package gembocli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func TestTransfersPlanShowsTheStepsAndWhatIsLeft(t *testing.T) {
	f := newFakeAPI(t)
	plan := Plan{
		Coin: "USDT", Amount: decimal.NewFromInt(500), From: PlanEnd{AccountID: "a1", Name: "binance main"}, To: PlanEnd{AccountID: "a2", Name: "bybit main"},
		Possible: true, NetworkName: "Tron (TRC20)", Fee: some("1"), Arrives: some("499"), Warnings: []string{"binance needs 650\x1b[31m"},
		Steps: []TransferStep{{N: 1, Instruction: "Withdraw 500 USDT", Address: "Tdest", Tag: "7", Contract: "TR7N"}},
		After: []AccountAfter{
			{Name: "binance main", Held: some("1000"), After: some("500"), Need: some("650"), Short: true},
			{Name: "bybit main", Held: some("250"), After: some("749"), InTransit: decimal.NewFromInt(30), Notes: []string{"no price"}},
		},
	}
	f.onData("GET /v1/transfers/plan", http.StatusOK, plan)
	args := []string{"transfers", "plan", "-from", "a1:spot", "-to", "a2", "-coin", "USDT", "-amount", "500"}
	r := f.run("", args...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Move 500 USDT from binance main to bybit main", "Tron (TRC20)", "Fee: 1. Arrives: 499.",
		"1. Withdraw 500 USDT", "address Tdest, tag 7", "token contract TR7N", "SHORT of what it needs", "need not known: no price",
		"Nothing was sent", "transfers track -from a1:spot -to a2 -coin USDT -amount 500")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
	if asked := f.askedFor(http.MethodGet, "/v1/transfers/plan"); len(asked) != 1 ||
		asked[0].Path != "/v1/transfers/plan?amount=500&coin=USDT&from=a1&from_wallet=spot&to=a2" {
		t.Errorf("asked %+v", asked)
	}

	// One that cannot be planned says why, and the command fails.
	f.onData("GET /v1/transfers/plan", http.StatusOK, Plan{Coin: "USDT", Amount: decimal.NewFromInt(500), Blockers: []string{"the balance is too old"}})
	r = f.run("", args...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "It cannot be planned:", "the balance is too old")
	mustNotContain(t, "stdout", r.stdout, "transfers track", "Fee:")

	for _, bad := range [][]string{
		{"transfers", "plan", "-to", "a2", "-coin", "USDT", "-amount", "5"},
		{"transfers", "plan", "-from", "a1", "-to", "a2", "-coin", "USDT", "-amount", "-5"},
		{"transfers", "plan", "-from", "a1", "-to", "a2", "-coin", "USDT", "-amount", "5", "extra"},
		{"transfers"}, {"transfers", "send"},
	} {
		wantCode(t, f.run("", bad...), 2)
	}
}

func transfer(status string) TransferView {
	return TransferView{
		Transfer: Transfer{ID: "t1", Coin: "USDT", Amount: decimal.NewFromInt(500), Origin: "planned", Purpose: "margin", Status: status,
			PlannedFee: some("1"), PlannedArrives: some("499"), CreatedAt: apiNow, ExpiresAt: apiNow.AddDate(0, 0, 7),
			Steps: []TransferStep{{N: 1, Instruction: "Withdraw 500 USDT", Followed: true, Status: "planned", MovementIDs: []string{}}}},
		FromName: "binance main", ToName: "bybit main",
	}
}

func TestTransfersAreTrackedAndShown(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("POST /v1/transfers", http.StatusOK, transfer("waiting"))
	r := f.run("", "transfers", "track", "-from", "a1", "-to", "a2:trading", "-coin", "USDT", "-amount", "500", "-purpose", "margin", "-origin", "rebalancing")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Following it. Nothing was sent", "Transfer t1: 500 USDT from binance main to bybit main",
		"Status waiting", "for: margin", "Nothing of it has been seen", "[planned]")
	body := f.askedFor(http.MethodPost, "/v1/transfers")[0].Body
	for _, want := range []string{`"from":"a1"`, `"to":"a2"`, `"to_wallet":"trading"`, `"amount":"500"`, `"purpose":"margin"`, `"origin":"rebalancing"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}

	// Two records that could be it.
	two := transfer("waiting")
	two.Candidates = []string{"m1", "m2"}
	two.Movements = []Movement{
		{ID: "m1", ExchangeID: "binance", Kind: "withdrawal", Coin: "USDT", Amount: decimal.NewFromInt(499), Status: "done", At: apiNow, TxID: "0xabc"},
		{ID: "m2", ExchangeID: "binance", Kind: "withdrawal", Coin: "USDT", Amount: decimal.NewFromInt(499), Status: "done", At: apiNow},
	}
	f.onData("GET /v1/transfers/t1", http.StatusOK, two)
	r = f.run("", "transfers", "show", "t1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "could be it", "0xabc", "Say which: ", "transfers match t1 RECORD")

	credited := transfer("credited")
	credited.ActualFee, credited.Arrived, credited.SentAt, credited.CreditedAt, credited.Proof = some("1"), some("499"), &apiNow, &apiNow, "venue"
	credited.Steps[0].MovementIDs = []string{"m1"}
	credited.Movements = two.Movements[:1]
	f.onData("POST /v1/transfers/t1/match", http.StatusOK, credited)
	r = f.run("", "transfers", "match", "t1", "m1", "m9")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Matched", "actual 1", "actual 499", "arrived")
	if body := f.askedFor(http.MethodPost, "/v1/transfers/t1/match")[0].Body; body != `{"movement_ids":["m1","m9"]}` {
		t.Errorf("body %s", body)
	}

	mine := transfer("credited")
	mine.Proof = "operator"
	f.onData("POST /v1/transfers/t1/confirm", http.StatusOK, mine)
	r = f.run("", "transfers", "confirm", "t1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Confirmed", "credited (on your word)")
	f.onData("POST /v1/transfers/t1/cancel", http.StatusOK, transfer("cancelled"))
	r = f.run("", "transfers", "cancel", "t1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "No longer followed")

	f.onData("GET /v1/transfers", http.StatusOK, []TransferView{two})
	r = f.run("", "transfers", "list", "-all")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "t1", "waiting, say which record", "binance main", "unknown", "margin")
	if asked := f.askedFor(http.MethodGet, "/v1/transfers?all=true"); len(asked) != 1 {
		t.Errorf("asked %+v", f.asked())
	}
	f.onData("GET /v1/transfers", http.StatusOK, []TransferView{})
	mustContain(t, "stdout", f.run("", "transfers", "list").stdout, "no transfer is followed")

	for _, bad := range [][]string{{"transfers", "show"}, {"transfers", "match", "t1"}, {"transfers", "cancel", "a", "b"}, {"transfers", "list", "x"}} {
		wantCode(t, f.run("", bad...), 2)
	}
}

func TestRebalanceSuggestsAndSaysWhatItDoesNotKnow(t *testing.T) {
	f := newFakeAPI(t)
	settings := RebalanceSettings{Coin: "USDT", Targets: map[string]decimal.Decimal{"binance": decimal.NewFromInt(50), "bybit": decimal.NewFromInt(50)},
		DriftPct: decimal.NewFromInt(10), DriftAmount: decimal.NewFromInt(100)}
	report := RebalanceReport{
		Settings: settings,
		Report: Report{Coin: "USDT", Total: some("1000"), Complete: true, Venues: []RebalanceVenue{
			{ExchangeID: "binance", TargetPct: decimal.NewFromInt(50), Held: some("900"), Free: some("900"), Need: some("0"), Target: some("500"), Gap: some("400"), Drifted: true},
			{ExchangeID: "bybit", TargetPct: decimal.NewFromInt(50), Held: some("100"), Free: some("100"), Need: some("200"), Target: some("500"), Gap: some("-400"), Drifted: true, Short: true},
		}},
		Moves: []SuggestedMove{
			{Move: Move{From: RebalanceEnd{AccountID: "a1", Name: "binance main"}, To: RebalanceEnd{AccountID: "a2", Name: "bybit main"}, Amount: decimal.NewFromInt(400)},
				Possible: true, NetworkName: "Tron (TRC20)", Fee: some("1")},
			{Move: Move{From: RebalanceEnd{Name: "binance main"}, To: RebalanceEnd{Name: "okx"}, Amount: decimal.NewFromInt(5)}, Blockers: []string{"below the least"}},
		},
	}
	f.onData("GET /v1/rebalance", http.StatusOK, []RebalanceReport{report})
	r := f.run("", "rebalance")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "USDT: total 1000", "+400", "-400", "drifted", "SHORT of what it needs",
		"400 USDT from binance main to bybit main over Tron (TRC20), fee 1", "transfers plan -from a1 -to a2 -coin USDT -amount 400",
		"cannot be planned: below the least")

	report.Report = Report{Coin: "USDT", Venues: []RebalanceVenue{{ExchangeID: "binance", TargetPct: decimal.NewFromInt(100)}},
		Problems: []string{"the wallets of binance main have not been read"}}
	report.Moves = []SuggestedMove{}
	f.onData("GET /v1/rebalance", http.StatusOK, []RebalanceReport{report})
	r = f.run("", "rebalance", "-coin", "USDT")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "total unknown", "Not known: the wallets of binance main")
	mustNotContain(t, "stdout", r.stdout, "Suggested moves", "Nothing to move")
	mustContain(t, "stderr", r.stderr, "nothing is suggested")

	f.onData("GET /v1/rebalance", http.StatusOK, []RebalanceReport{})
	mustContain(t, "stdout", f.run("", "rebalance").stdout, "no targets are set")

	f.onData("PUT /v1/rebalance/settings/USDT", http.StatusOK, settings)
	r = f.run("", "rebalance", "set", "-coin", "USDT", "-target", "bybit=50%", "-target", "Binance=50", "-buffer", "20", "-drift-pct", "5")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "binance 50%, bybit 50%")
	body := f.askedFor(http.MethodPut, "/v1/rebalance/settings/USDT")[0].Body
	if body != `{"targets":{"binance":"50","bybit":"50"},"buffer_amount":"20","drift_pct":"5"}` {
		t.Errorf("body %s", body)
	}
	f.onData("DELETE /v1/rebalance/settings/USDT", http.StatusOK, map[string]string{"coin": "USDT"})
	r = f.run("", "rebalance", "clear", "-coin", "USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "forgotten")

	for _, bad := range [][]string{
		{"rebalance", "set", "-coin", "USDT"}, {"rebalance", "set", "-target", "bybit=100"},
		{"rebalance", "set", "-coin", "USDT", "-target", "bybit"}, {"rebalance", "set", "-coin", "USDT", "-target", "bybit=1", "-target", "bybit=2"},
		{"rebalance", "clear"}, {"rebalance", "now"},
	} {
		wantCode(t, f.run("", bad...), 2)
	}
}
