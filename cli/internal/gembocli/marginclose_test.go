package gembocli

import (
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// Tests of positions margin-close (issue #379).

func closeOn() MarginCloseSettings {
	return MarginCloseSettings{Enabled: true, ClosePct: decimal.NewNullDecimal(decimalOf("8"))}
}

// closeGuard is a guard that sends the closes, unless a test takes that away.
func closeGuard(mode string, on bool) map[string]any {
	g := guardData(mode, false)
	g["settings"].(map[string]any)["automatic"] = map[string]bool{"margin_close": on}
	return g
}

func marginCloseAPI(t *testing.T) *fakeAPI {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/order-guard", http.StatusOK, closeGuard("live", true))
	f.onData("GET /v1/positions/pos-a/margin/close", http.StatusOK, closeOn())
	f.onData("PUT /v1/positions/pos-a/margin/close", http.StatusOK, closeOn())
	f.onData("DELETE /v1/positions/pos-a/margin/close", http.StatusOK, MarginCloseSettings{})
	return f
}

func TestMarginCloseShowsAndSwitchesOff(t *testing.T) {
	f := marginCloseAPI(t)
	r := f.run("", "positions", "margin-close", "pos-a")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Both legs of position pos-a are closed", "8% from liquidation")

	r = f.run("", "positions", "margin-close", "pos-a", "off")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "not closed by itself")
	if got := f.askedFor("DELETE", "/v1/positions/pos-a/margin/close"); len(got) != 1 {
		t.Errorf("deletes %v", got)
	}
}

// Switching it on asks first: it sends real orders by itself.
func TestMarginCloseOnAsksFirst(t *testing.T) {
	f := marginCloseAPI(t)
	r := f.run("n\n", "positions", "margin-close", "pos-a", "on", "-trigger", "6")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "Close both legs of position pos-a", "at 6% from liquidation", "real orders")
	if got := f.askedFor("PUT", "/v1/positions/pos-a/margin/close"); len(got) != 0 {
		t.Fatalf("asked %v", got)
	}

	r = f.run("y\n", "positions", "margin-close", "pos-a", "on", "-trigger", "6", "-now")
	wantCode(t, r, 0)
	got := f.askedFor("PUT", "/v1/positions/pos-a/margin/close")
	if len(got) != 1 {
		t.Fatalf("puts %v", got)
	}
	if body := decodeBody(t, got[0]); body["close_pct"] != "6" || body["accept_met"] != true {
		t.Errorf("body %v", body)
	}

	// With no flags nothing is named, and the API takes what it has.
	wantCode(t, f.run("", "positions", "margin-close", "-yes", "pos-a", "on"), 0)
	got = f.askedFor("PUT", "/v1/positions/pos-a/margin/close")
	if got[1].Body != "{}\n" && got[1].Body != "{}" {
		t.Errorf("body %q", got[1].Body)
	}
}

// The choice is stored all the same when the server sends nothing now, and the
// operator is told.
func TestMarginCloseOnSaysWhenTheServerClosesNothing(t *testing.T) {
	for want, guard := range map[string]map[string]any{
		"mode is dry_run": closeGuard("dry_run", true),
		"switch is off":   closeGuard("live", false),
	} {
		f := marginCloseAPI(t)
		f.onData("GET /v1/order-guard", http.StatusOK, guard)
		r := f.run("", "positions", "margin-close", "-yes", "pos-a", "on")
		wantCode(t, r, 0)
		mustContain(t, "stderr", r.stderr, want)
		if got := f.askedFor("PUT", "/v1/positions/pos-a/margin/close"); len(got) != 1 {
			t.Errorf("%s: puts %v", want, got)
		}
	}
}

func TestMarginCloseRefusalSaysWhatToDo(t *testing.T) {
	f := marginCloseAPI(t)
	f.on("PUT /v1/positions/pos-a/margin/close", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "close_met", "refused")
	})
	r := f.run("", "positions", "margin-close", "-yes", "pos-a", "on")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "with -now")
}

func TestMarginCloseUsage(t *testing.T) {
	f := marginCloseAPI(t)
	for _, args := range [][]string{
		{}, {"pos-a", "maybe"}, {"pos-a", "-trigger", "8"}, {"pos-a", "off", "-now"},
		{"pos-a", "on", "-trigger", "-5"}, {"pos-a", "on", "-trigger", "abc"},
	} {
		wantCode(t, f.run("", append([]string{"positions", "margin-close"}, args...)...), 2)
	}
	wantCode(t, f.run("", "-json", "positions", "margin-close", "pos-a", "on"), 2)
	if got := f.asked(); len(got) != 0 {
		t.Errorf("asked %v", got)
	}
}
