package gembocli

// "deals arm" (issue #216).

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// armArgs arm a funding deal that the fixtures' opportunity does not meet yet.
func armArgs(more ...string) []string {
	args := append([]string{"deals", "arm"}, openArgs[2:]...)
	return append(append(args, "-min-net-apr", "30", "-max-impact", "0.5", "-expires-in", "4h"), more...)
}

// armAPI is the fixtures' API that stores an armed deal.
func armAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := edgeAPI(t)
	f.onData("POST /v1/deals", http.StatusCreated, Deal{
		ID: "deal-9", State: dealArmed, Origin: "operator", ExpiresAt: new(apiNow.Add(4 * time.Hour)),
	})
	return f
}

func TestDealsArmShowsWhatItWaitsForAsksAndArms(t *testing.T) {
	f := armAPI(t)
	r := f.run("y\n", armArgs("-min-top-usd", "5000", "-max-offer-age", "5s")...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"waits for net APR after fees at least 30%, max impact 0.5%, at least 5000 USD at the quoted prices, quotes at most 5s old",
		"until     2020-03-01T14:00:0",
		"now       the net APR after fees is 18.2%, below the minimum",
		"armed entry is switched OFF",
		"Armed deal deal-9 on "+f.srv.URL+"; it waits until 2020-03-01T14:00:00Z. No order was sent.",
		"deals show deal-9", "deals cancel deal-9")
	mustContain(t, "stderr", r.stderr, "Arm this deal on "+f.srv.URL+"?", "with real orders")

	calls := createCalls(f)
	if len(calls) != 1 {
		t.Fatalf("create calls = %d, want 1", len(calls))
	}
	body := decodeBody(t, calls[0])
	for field, want := range map[string]any{
		"enter": "when", "min_net_apr": "30", "max_impact_pct": "0.5", "min_top_usd": "5000",
		"max_offer_age_ms": float64(5000), "long_credential_id": "cred-bybit", "requested_size": "0.002",
	} {
		if body[field] != want {
			t.Errorf("%s = %v, want %v", field, body[field], want)
		}
	}
	// What is shown now says nothing of what will be acted on.
	if _, ok := body["offer"]; ok {
		t.Error("an armed deal sent the offer it showed")
	}
	expires, err := time.Parse(time.RFC3339, body["expires_at"].(string))
	if err != nil || expires.Sub(apiNow.Add(4*time.Hour)).Abs() > time.Minute {
		t.Errorf("expires_at = %v, want 4h past the API's clock", body["expires_at"])
	}
	// The preflight is asked without the limit that the deal waits for.
	for _, c := range f.askedFor("POST", "/v1/positions/preflight-open") {
		if _, ok := decodeBody(t, c)["max_impact_pct"]; ok {
			t.Error("the preflight was asked with the max impact")
		}
	}
}

func TestDealsArmAtATimeAndWhenTheEdgeIsThere(t *testing.T) {
	f := armAPI(t)
	r := f.run("", "deals", "arm", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.002",
		"-min-net-apr", "10", "-max-impact", "0.5", "-expires-at", "2020-03-01T11:30:00Z", "-yes")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "until     2020-03-01T11:30:00Z", "may open as soon as it is armed")
	mustNotContain(t, "stderr", r.stderr, "Arm this deal")
	if body := decodeBody(t, createCalls(f)[0]); body["expires_at"] != "2020-03-01T11:30:00Z" {
		t.Errorf("expires_at = %v", body["expires_at"])
	}
}

func TestDealsArmForAScript(t *testing.T) {
	f := armAPI(t)
	r := f.run("", append([]string{"-json"}, armArgs("-yes")...)...)
	wantCode(t, r, 0)
	var got struct {
		Deal      Deal            `json:"deal"`
		Preflight json.RawMessage `json:"preflight"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Deal.ID != "deal-9" || len(got.Preflight) == 0 {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
}

func TestDealsArmSendsNothingWithoutAYesOrAnOpenThatPasses(t *testing.T) {
	f := armAPI(t)
	r := f.run("n\n", armArgs()...)
	wantCode(t, r, 1)
	if len(createCalls(f)) != 0 {
		t.Error("armed without a yes")
	}

	f = armAPI(t)
	f.onData("POST /v1/positions/preflight-open", http.StatusOK, preflightData(false))
	r = f.run("y\n", armArgs()...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "nothing was armed")
	if len(createCalls(f)) != 0 {
		t.Error("armed an open the preflight refuses")
	}
}

func TestDealsArmRefusesWhatTheAPIWould(t *testing.T) {
	base := append([]string{"deals", "arm"}, openArgs[2:]...)
	full := []string{"-min-net-apr", "30", "-max-impact", "0.5", "-expires-in", "4h"}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"-max-impact", "0.5", "-expires-in", "4h"}, "needs -min-net-apr"},
		{[]string{"-target-spread", "0.1", "-max-impact", "0.5", "-expires-in", "4h"}, "needs -min-net-spread"},
		{[]string{"-min-net-apr", "30", "-expires-in", "4h"}, "needs -max-impact"},
		{[]string{"-min-net-apr", "30", "-max-impact", "0.5"}, "one of -expires-in and -expires-at"},
		{append(full[:len(full):len(full)], "-expires-at", "2020-03-01T11:30:00Z"), "one of -expires-in and -expires-at"},
		{append(full[:4:4], "-expires-in", "-1h"), "-expires-in must be positive"},
		{append(full[:4:4], "-expires-at", "noon"), "is not a time"},
		{append(full[:len(full):len(full)], "-min-top-usd", "0"), "-min-top-usd"},
	} {
		f := armAPI(t)
		r := f.run("y\n", append(base[:len(base):len(base)], tt.args...)...)
		wantCode(t, r, 2)
		mustContain(t, "stderr", r.stderr, tt.want)
		if len(f.asked()) != 0 {
			t.Errorf("%v: requests %+v", tt.args, f.asked())
		}
	}
}

// What the order guard says is said, and refuses no arm: the deal waits.
func TestDealsArmSaysWhatWouldHoldIt(t *testing.T) {
	for _, tt := range []struct {
		name  string
		guard map[string]any
		want  []string
	}{
		{"on", armGuard("live", false, true), []string{"mode live, not halted, your trading not paused, armed entry on"}},
		{"halted", armGuard("live", true, true), []string{"the deal waits until trading resumes: the platform is halted since 2026-12-06T09:30:00Z"}},
		{"paused", func() map[string]any {
			g := armGuard("live", false, true)
			g["trading_paused_at"] = "2026-12-06T09:15:00Z"
			return g
		}(), []string{"you paused your own trading at 2026-12-06T09:15:00Z: nothing is armed until you resume it"}},
		{"mode off", armGuard("off", false, true), []string{"mode is off: the deal waits"}},
		{"dry run", armGuard("dry_run", false, true), []string{"mode is dry_run"}},
		{"switched off", armGuard("live", false, false), []string{"armed entry is switched OFF"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := armAPI(t)
			f.onData("GET /v1/order-guard", http.StatusOK, tt.guard)
			r := f.run("", armArgs("-yes")...)
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, tt.want...)
		})
	}
}

func armGuard(mode string, halted, on bool) map[string]any {
	g := guardData(mode, halted)
	g["settings"].(map[string]any)["automatic"] = map[string]bool{"armed_entry": on}
	return g
}

func TestDealsListShowsUntilWhenADealWaits(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/deals", http.StatusOK, []DealSummary{{
		ID: "deal-9", State: dealArmed, Symbol: "BTC/USDT:USDT", ExpiresAt: new(apiNow.Add(time.Hour)),
	}})
	r := f.run("", "deals", "list", "-state", "armed")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "armed until 2020-03-01T11:00:00Z")
}
