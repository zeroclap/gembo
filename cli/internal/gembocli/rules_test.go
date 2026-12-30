package gembocli

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestParseRule(t *testing.T) {
	got, err := parseRule("funding_apr > 5 and spread>=-0.5% AND funding_8h < .01")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"funding_apr > 5", "spread >= -0.5", "funding_8h < 0.01"}
	var have []string
	for _, c := range got.Conditions {
		have = append(have, c.Figure+" "+c.Op+" "+c.Limit.String())
	}
	if !slices.Equal(have, want) {
		t.Errorf("conditions = %v, want %v", have, want)
	}
	for _, bad := range []string{"", "spread", "spread = 1", "spread > one", "spread > 1 or funding_apr > 2", "spread > 1 and", "1 > spread"} {
		if r, err := parseRule(bad); err == nil {
			t.Errorf("parseRule(%q) = %+v, want an error", bad, r)
		}
	}
}

func TestParseHold(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"7d": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute, "4h": 4 * time.Hour, "0": 0,
	} {
		if got, err := parseHold(text); err != nil || got != want {
			t.Errorf("parseHold(%q) = %v, %v; want %v", text, got, err, want)
		}
	}
	for _, bad := range []string{"", "d", "-1d", "1.5d", "seven days", "7w"} {
		if got, err := parseHold(bad); err == nil {
			t.Errorf("parseHold(%q) = %v, want an error", bad, got)
		}
	}
}

func armRuleArgs(more ...string) []string {
	args := []string{"deals", "arm", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx",
		"-size", "0.002", "-max-impact", "0.5", "-expires-in", "4h",
		"-enter", "funding_apr > 5 and spread > 1", "-chunk", "0.001"}
	return append(args, more...)
}

func armedRulesReply() map[string]any {
	return map[string]any{
		"id": "deal-9", "state": "armed", "origin": "operator",
		"work_order": workOrderFixture(),
		"warnings":   []string{"exit rule 1 looks at funding alone"},
	}
}

func workOrderFixture() map[string]any {
	return map[string]any{
		"id": "work-1", "deal_id": "deal-9", "symbol": "BTC/USDT:USDT",
		"long_exchange_id": "bybit", "short_exchange_id": "okx", "phase": "entry", "state": "waiting",
		"size_type": "quantity", "requested_size": "0.002", "created_at": apiNow,
		"entry": map[string]any{
			"rules":      []any{ruleFixture("funding_apr", ">", "5", false)},
			"chunk_size": "0.001", "confirm_for_ms": 5000, "max_impact_pct": "0.5", "expires_at": apiNow.Add(4 * time.Hour),
		},
		"exit": map[string]any{
			"rules": []any{ruleFixture("spread", "<", "0", false)}, "chunk_size": "0.001",
			"confirm_for_ms": 5000, "stop_loss_spread_pct": "3", "max_hold_ms": 604800000, "at_max_hold": "close",
		},
		"progress": map[string]any{"entry_done": "0", "entry_chunks": 0, "exit_base_qty": "0", "exit_chunks": 0},
		"now": map[string]any{
			"read_at": apiNow,
			"rules": []any{map[string]any{"rule": 1, "met": false, "conditions": []any{
				map[string]any{"figure": "funding_apr", "op": ">", "limit": "5", "value": "43.8", "met": true},
				map[string]any{"figure": "spread", "op": ">", "limit": "1", "value": nil, "unknown": "quote_stale", "met": false},
			}}},
			"entry_expires_in_ms": 3600000,
		},
	}
}

func ruleFixture(figure, op, limit string, allAtOnce bool) map[string]any {
	return map[string]any{"all_at_once": allAtOnce, "conditions": []any{
		map[string]any{"figure": figure, "op": op, "limit": limit},
	}}
}

func TestDealsArmWithRulesAsksAndArms(t *testing.T) {
	f := armAPI(t)
	f.onData("POST /v1/deals", http.StatusCreated, armedRulesReply())
	r := f.run("y\n", armRuleArgs("-exit", "spread < 0", "-exit-all", "funding_apr < -10",
		"-exit-chunk", "0", "-stop-loss-spread", "3", "-max-hold", "7d", "-at-max-hold", "close", "-confirm-for", "2s")...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"enter     funding_apr > 5 and spread > 1",
		"in chunks of 0.001, once a rule has held for 2s; max impact 0.5%",
		"exit      spread < 0", "funding_apr < -10  (all at once)",
		"stop-loss exit spread 3% closes all", "max hold  168h0m0s, then closes all",
		"armed entry is switched OFF", "exit orders are switched OFF",
		"Armed deal deal-9 with work order work-1", "No order was sent.",
		"entry rule 1 does not hold", "funding_apr > 5: now 43.8, met", "spread > 1: now unknown (quote_stale), not met",
		"warning: exit rule 1 looks at funding alone",
		"rules show work-1", "rules cancel work-1")
	mustContain(t, "stderr", r.stderr, "enters and exits it by itself, with real orders")

	body := decodeBody(t, createCalls(f)[0])
	for _, field := range []string{"min_net_apr", "min_net_spread", "target_spread_pct", "stop_loss_spread_pct", "max_hold_duration", "offer"} {
		if _, ok := body[field]; ok {
			t.Errorf("the request states %s, which is of no deal with rules", field)
		}
	}
	entry, exit := body["entry"].(map[string]any), body["exit"].(map[string]any)
	if entry["chunk_size"] != "0.001" || entry["confirm_for_ms"] != float64(2000) || len(entry["rules"].([]any)) != 1 {
		t.Errorf("entry = %v", entry)
	}
	if _, ok := exit["chunk_size"]; ok {
		t.Errorf("-exit-chunk 0 is all at once, not a chunk of %v", exit["chunk_size"])
	}
	rules := exit["rules"].([]any)
	if len(rules) != 2 || rules[1].(map[string]any)["all_at_once"] != true {
		t.Errorf("exit rules = %v", rules)
	}
	if exit["max_hold_duration"] != float64(604800) || exit["at_max_hold"] != "close" || exit["stop_loss_spread_pct"] != "3" {
		t.Errorf("exit = %v", exit)
	}
	// An armed deal with rules waits for no edge, so none is read.
	if calls := f.askedFor("GET", "/v1/arbitrage/"); len(calls) != 0 {
		t.Errorf("read the opportunities: %v", calls)
	}
}

func TestDealsArmRefusesRulesThatDoNotAddUp(t *testing.T) {
	withoutEnter := []string{"deals", "arm", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx",
		"-size", "0.002", "-max-impact", "0.5", "-expires-in", "4h", "-min-net-apr", "1"}
	for name, test := range map[string]struct {
		args []string
		want string
	}{
		"an edge and rules":     {armRuleArgs("-min-net-apr", "1"), "-min-net-apr is not taken with -enter"},
		"a portion":             {armRuleArgs("-portion", "0.001"), "-portion is not taken with -enter"},
		"exit without max hold": {armRuleArgs("-exit", "spread < 0", "-at-max-hold", "close"), "need -max-hold"},
		"exit without then":     {armRuleArgs("-exit", "spread < 0", "-max-hold", "1d"), "need -at-max-hold"},
		"stop-loss alone":       {armRuleArgs("-stop-loss-spread", "3"), "are of exit rules"},
		"chunk of nothing":      {armRuleArgs("-chunk", "0"), "-chunk"},
		"a rule that is none":   {armRuleArgs("-exit", "spread is low"), "is not a condition"},
		"exit rules on an edge": {append(slices.Clone(withoutEnter), "-exit", "spread < 0"), "use \"rules add\""},
	} {
		f := armAPI(t)
		r := f.run("y\n", test.args...)
		if r.code != 2 {
			t.Errorf("%s: exit %d, want 2\n%s", name, r.code, r.stderr)
		}
		mustContain(t, name, r.stderr, test.want)
		if calls := createCalls(f); len(calls) != 0 {
			t.Errorf("%s: sent %v", name, calls)
		}
	}
}

func TestRulesListAndShow(t *testing.T) {
	f := newFakeAPI(t)
	held := workOrderFixture()
	held["hold_reason"], held["hold_detail"] = "guard", "the order guard holds it: armed entry is switched off"
	f.onData("GET /v1/work-orders", http.StatusOK, []any{held})
	f.onData("GET /v1/work-orders/{id}", http.StatusOK, held)

	r := f.run("", "rules", "list", "-all")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "work-1", "held: guard", "entry", "0 of 0.002")
	if calls := f.askedFor("GET", "/v1/work-orders?all=true"); len(calls) != 1 {
		t.Errorf("-all asked %v", f.asked())
	}

	r = f.run("", "rules", "show", "work-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"work order work-1", "state     held: guard (entry)", "armed entry is switched off",
		"enter     funding_apr > 5", "exit      spread < 0", "stop-loss exit spread 3% closes all",
		"spread > 1: now unknown (quote_stale), not met", "entry expires in 1h0m0s")

	wantCode(t, f.run("", "rules", "show"), 2)
	wantCode(t, f.run("", "rules", "nothing"), 2)
}

func TestRulesAddAsksWithTheTermsAndSendsThem(t *testing.T) {
	f := edgeAPI(t)
	f.onData("GET /v1/positions/{id}", http.StatusOK, PositionView{Position: Position{
		ID: "pos-1", Symbol: "BTC/USDT:USDT", LongExchangeID: "bybit", ShortExchangeID: "okx", Status: PositionStatusOpen,
	}})
	reply := workOrderFixture()
	reply["phase"], reply["warnings"] = "exit", []string{"an exit rule holds now"}
	f.onData("POST /v1/work-orders", http.StatusCreated, reply)

	args := []string{"rules", "add", "pos-1", "-exit", "spread < 0", "-chunk", "0.001", "-max-hold", "3d", "-at-max-hold", "keep"}
	r := f.run("n\n", args...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "pos-1: BTC/USDT:USDT long bybit, short okx", "exit      spread < 0",
		"then ends the exit rules and keeps the position", "exit orders are switched OFF", "with real orders")
	if calls := f.askedFor("POST", "/v1/work-orders"); len(calls) != 0 {
		t.Fatalf("sent without a yes: %v", calls)
	}

	r = f.run("y\n", args...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Added exit rules on", "No order was sent.", "warning: an exit rule holds now")
	body := decodeBody(t, f.askedFor("POST", "/v1/work-orders")[0])
	exit := body["exit"].(map[string]any)
	if body["position_id"] != "pos-1" || exit["chunk_size"] != "0.001" ||
		exit["max_hold_duration"] != float64(259200) || exit["at_max_hold"] != "keep" {
		t.Errorf("request = %v", body)
	}

	wantCode(t, f.run("y\n", "rules", "add", "pos-1", "-max-hold", "3d", "-at-max-hold", "keep"), 2)
	wantCode(t, f.run("y\n", "rules", "add", "pos-1", "-exit", "spread < 0"), 2)
}

func TestRulesChangeKeepsWhatIsNotStated(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/work-orders/{id}", http.StatusOK, workOrderFixture())
	f.onData("PUT /v1/work-orders/{id}", http.StatusOK, workOrderFixture())

	r := f.run("y\n", "rules", "change", "work-1", "-exit-all", "spread < -1", "-stop-loss-spread", "0")
	wantCode(t, r, 0)
	calls := f.askedFor("PUT", "/v1/work-orders/work-1")
	if len(calls) != 1 {
		t.Fatalf("PUT calls = %v", calls)
	}
	body := decodeBody(t, calls[0])
	if _, ok := body["entry"]; ok {
		t.Error("a change of the exit sent the entry")
	}
	exit := body["exit"].(map[string]any)
	if exit["chunk_size"] != "0.001" || exit["max_hold_duration"] != float64(604800) || exit["at_max_hold"] != "close" {
		t.Errorf("what was not stated is not kept: %v", exit)
	}
	if _, ok := exit["stop_loss_spread_pct"]; ok {
		t.Errorf("-stop-loss-spread 0 removes the stop-loss: %v", exit)
	}
	rule := exit["rules"].([]any)[0].(map[string]any)
	if rule["all_at_once"] != true {
		t.Errorf("rule = %v", rule)
	}

	r = f.run("", "rules", "change", "work-1", "-chunk", "0.002", "-yes")
	wantCode(t, r, 0)
	body = decodeBody(t, f.askedFor("PUT", "/v1/work-orders/work-1")[1])
	entry := body["entry"].(map[string]any)
	if entry["chunk_size"] != "0.002" || len(entry["rules"].([]any)) != 1 || body["exit"] != nil {
		t.Errorf("request = %v", body)
	}
	if _, err := decimal.NewFromString(entry["chunk_size"].(string)); err != nil {
		t.Error(err)
	}

	wantCode(t, f.run("", "rules", "change", "work-1", "-yes"), 2)
}

func TestRulesCancelWaitsForAChunk(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/work-orders/{id}", http.StatusOK, workOrderFixture())
	tries := 0
	f.on("DELETE /v1/work-orders/{id}", func(w http.ResponseWriter, _ *http.Request) {
		if tries++; tries == 1 {
			fail(w, http.StatusConflict, "chunk_in_flight", "a chunk is being sent")
			return
		}
		reply(w, http.StatusOK, workOrderFixture())
	})

	r := f.run("y\n", "rules", "cancel", "work-1", "-side", "entry")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, "Cancel the entry of work order work-1", "waiting for it to finish")
	mustContain(t, "stdout", r.stdout, "Cancelled on", "No order was sent.")
	if calls := f.askedFor("DELETE", "/v1/work-orders/work-1?side=entry"); len(calls) != 2 {
		t.Errorf("calls = %v", f.asked())
	}

	wantCode(t, f.run("", "rules", "cancel", "work-1", "-side", "both"), 2)
}
