package gembocli

import (
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// Tests of positions auto-margin (issue #377).

func topUpOn() MarginTopUpSettings {
	known := func(v string) decimal.NullDecimal { return decimal.NewNullDecimal(decimalOf(v)) }
	return MarginTopUpSettings{
		Enabled: true, TriggerPct: known("20"), TargetPct: known("35"),
		Legs: []MarginTopUpLeg{
			{Leg: "long", ExchangeID: "bybit", Covered: true},
			{Leg: "short", ExchangeID: "whitebit", Why: "the leg is on cross margin, which takes no margin of its own"},
		},
	}
}

// topUpGuard is a guard that sends top-ups, unless a test takes that away.
func topUpGuard(mode string, on, caps bool) map[string]any {
	g := guardData(mode, false)
	s := g["settings"].(map[string]any)
	s["automatic"] = map[string]bool{"margin_topup": on}
	if caps {
		s["caps"].(map[string]any)["margin_topup"] = map[string]string{
			"max_transfer_usd": "1", "max_leg_day_usd": "2", "max_account_day_usd": "4", "reserve_usd": "2",
		}
	}
	return g
}

func topUpAPI(t *testing.T) *fakeAPI {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/order-guard", http.StatusOK, topUpGuard("live", true, true))
	f.onData("GET /v1/positions/pos-a/margin/auto", http.StatusOK, topUpOn())
	f.onData("PUT /v1/positions/pos-a/margin/auto", http.StatusOK, topUpOn())
	f.onData("DELETE /v1/positions/pos-a/margin/auto", http.StatusOK, MarginTopUpSettings{
		Legs: []MarginTopUpLeg{{Leg: "long", ExchangeID: "bybit", Covered: true}},
	})
	return f
}

func TestAutoMarginShowsAndSwitchesOff(t *testing.T) {
	f := topUpAPI(t)
	r := f.run("", "positions", "auto-margin", "pos-a")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "added by itself", "under 20% from liquidation", "back to 35%",
		"long  bybit        takes margin of its own", "not covered: the leg is on cross margin")

	r = f.run("", "positions", "auto-margin", "pos-a", "off")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "not added by itself")
	if got := f.askedFor("DELETE", "/v1/positions/pos-a/margin/auto"); len(got) != 1 {
		t.Errorf("deletes %v", got)
	}
}

// Switching it on asks first: it moves real money by itself.
func TestAutoMarginOnAsksFirst(t *testing.T) {
	f := topUpAPI(t)
	r := f.run("n\n", "positions", "auto-margin", "pos-a", "on", "-trigger", "25", "-target", "40")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "by itself to position pos-a", "under 25% from liquidation, to 40%", "real money")
	if got := f.askedFor("PUT", "/v1/positions/pos-a/margin/auto"); len(got) != 0 {
		t.Fatalf("asked %v", got)
	}

	r = f.run("y\n", "positions", "auto-margin", "pos-a", "on", "-trigger", "25", "-target", "40", "-now",
		"-after-unknown", "t-1", "-after-unknown", "t-2")
	wantCode(t, r, 0)
	got := f.askedFor("PUT", "/v1/positions/pos-a/margin/auto")
	if len(got) != 1 {
		t.Fatalf("puts %v", got)
	}
	body := decodeBody(t, got[0])
	if body["trigger_pct"] != "25" || body["target_pct"] != "40" || body["accept_met"] != true ||
		len(body["after_unknown"].([]any)) != 2 {
		t.Errorf("body %v", body)
	}

	// With no flags nothing is named, and the API takes what it has.
	wantCode(t, f.run("", "positions", "auto-margin", "-yes", "pos-a", "on"), 0)
	got = f.askedFor("PUT", "/v1/positions/pos-a/margin/auto")
	if got[1].Body != "{}\n" && got[1].Body != "{}" {
		t.Errorf("body %q", got[1].Body)
	}
}

// The choice is stored all the same when the server sends nothing now, and the
// operator is told.
func TestAutoMarginOnSaysWhenTheServerAddsNothing(t *testing.T) {
	for want, guard := range map[string]map[string]any{
		"mode is dry_run":       topUpGuard("dry_run", true, true),
		"switch is off":         topUpGuard("live", false, true),
		"no caps for automatic": topUpGuard("live", true, false),
	} {
		f := topUpAPI(t)
		f.onData("GET /v1/order-guard", http.StatusOK, guard)
		r := f.run("", "positions", "auto-margin", "-yes", "pos-a", "on")
		wantCode(t, r, 0)
		mustContain(t, "stderr", r.stderr, want)
		if got := f.askedFor("PUT", "/v1/positions/pos-a/margin/auto"); len(got) != 1 {
			t.Errorf("%s: puts %v", want, got)
		}
	}
}

func TestAutoMarginRefusalsSayWhatToDo(t *testing.T) {
	for code, hint := range map[string]string{"trigger_met": "with -now", "margin_transfer_unknown": "-after-unknown"} {
		f := topUpAPI(t)
		f.on("PUT /v1/positions/pos-a/margin/auto", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusConflict, code, "refused")
		})
		r := f.run("", "positions", "auto-margin", "-yes", "pos-a", "on")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, hint)
	}
}

func TestAutoMarginUsage(t *testing.T) {
	f := topUpAPI(t)
	for _, args := range [][]string{
		{}, {"pos-a", "maybe"}, {"pos-a", "-trigger", "20"}, {"pos-a", "off", "-now"},
		{"pos-a", "on", "-trigger", "-5"}, {"pos-a", "on", "-target", "abc"},
	} {
		wantCode(t, f.run("", append([]string{"positions", "auto-margin"}, args...)...), 2)
	}
	wantCode(t, f.run("", "-json", "positions", "auto-margin", "pos-a", "on"), 2)
	if got := f.asked(); len(got) != 0 {
		t.Errorf("asked %v", got)
	}
}

func TestShowMarksATransferThatWasMadeByItself(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/positions/pos-a/orders", http.StatusOK, []ExchangeOrder{})
	auto := transferOf(MarginTransferDone, "")
	auto.Source = MarginByAutoTopUp
	transfers(f, auto)
	r := f.run("", "positions", "show", "pos-a")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "by itself")
}
