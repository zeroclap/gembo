package gembocli

// Tests of positions increase, reduce, add-margin and delete.

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/shopspring/decimal"
)

// holding is an open position with long and short base quantities on its legs.
func holding(long, short string) Position {
	p := at(PositionStatusOpen)
	p.LongFilledBaseQty, p.ShortFilledBaseQty = decimalOf(long), decimalOf(short)
	p.LongCollateral, p.LongMarginRatio, p.LongLiquidationPrice = decimalOf("50"), decimalOf("0.08"), decimalOf("41000")
	p.ShortCollateral = decimalOf("70")
	return p
}

func saying(p Position, message string) Position {
	p.ErrorMessage = message
	return p
}

// changeAPI is a fake API in which pos-a is read as each of seen in turn: the
// first read is the one before the question, and the rest are -wait's. A change
// is accepted and answered with the first.
func changeAPI(t *testing.T, seen ...Position) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	readings(f, "pos-a", seen...)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	f.onData("POST /v1/positions/pos-a/size", http.StatusAccepted, seen[0])
	f.onData("POST /v1/positions/pos-a/margin", http.StatusAccepted, struct {
		Position
		Transfer MarginTransfer `json:"margin_transfer"`
	}{seen[0], transferOf(MarginTransferRequested, "")})
	f.onData("GET /v1/positions/pos-a/margin/preview", http.StatusOK, preview("10"))
	f.on("DELETE /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return f
}

// ---- increase and reduce ----

func TestResizeAsksFirst(t *testing.T) {
	for _, action := range []string{"increase", "reduce"} {
		f := changeAPI(t, holding("0.5", "0.5"))
		r := f.run("n\n", "positions", action, "pos-a", "0.011")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, f.srv.URL, "pos-a", "BTC/USDT:USDT", "by 0.011 on each leg", "Order guard: mode live", "not confirmed")
		nothingChanged(t, f)
	}
}

func TestResizeAsksForTheChangeAndClaimsNoMore(t *testing.T) {
	for _, action := range []string{"increase", "reduce"} {
		f := changeAPI(t, holding("0.5", "0.5"))
		r := f.run("y\n", "positions", action, "pos-a", "0.0110")
		wantCode(t, r, 0)
		wantExactBody(t, oneChange(t, f, "POST", "/v1/positions/pos-a/size"), map[string]any{"action": action, "delta_base_qty": "0.011"})
		mustContain(t, "stdout", r.stdout, "Asked position-manager to "+action+" position pos-a by 0.011", "Nothing has changed yet", "positions show pos-a")
	}
}

func TestResizeRefusesAWrongCommandLineBeforeAnythingIsSent(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	for _, args := range [][]string{
		{"increase"},
		{"increase", "pos-a"},
		{"increase", "pos-a", "0"},
		{"increase", "pos-a", "lots"},
		{"increase", "pos-a", "1", "2"},
		{"reduce", "pos-a", "-1"},
		{"reduce", "-wait", "-1s", "pos-a", "1"},
		{"reduce", "-no-such-flag", "pos-a", "1"},
	} {
		if r := f.run("y\n", append([]string{"positions"}, args...)...); r.code != 2 {
			t.Errorf("positions %v: exit %d, want 2\n%s", args, r.code, r.stderr)
		}
	}
	wantCode(t, f.run("", "-json", "positions", "increase", "pos-a", "1"), 2)
	if got := f.asked(); len(got) != 0 {
		t.Errorf("sent %+v, want nothing", got)
	}
}

func TestResizePrintsEachRefusalOfTheAPIInFull(t *testing.T) {
	for name, tt := range map[string]struct {
		status        int
		code, message string
		details       []ErrorDetail
		want          []string
	}{
		"a venue's limits": {400, "order_size_rejected", "order size rejected, no order was sent", []ErrorDetail{
			{Code: "min_contracts", Message: "below the minimum amount", Exchange: "bybit"},
			{Code: "amount_step", Message: "not a whole number of steps", Exchange: "okx"},
		}, []string{"[min_contracts] below the minimum amount (bybit)", "[amount_step] not a whole number of steps (okx)"}},
		"more than is held":                {400, "reduce_exceeds_position", "delta_base_qty exceeds current open base quantity", nil, nil},
		"not open":                         {409, "invalid_status", "position must be 'open' or 'partially_open' to adjust size, current: closing", nil, nil},
		"position-manager is not there":    {503, "position_manager_unavailable", "position-manager is not listening", nil, nil},
		"the position is not the caller's": {404, "not_found", "position not found", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := changeAPI(t, holding("0.5", "0.5"))
			f.on("POST /v1/positions/pos-a/size", func(w http.ResponseWriter, _ *http.Request) {
				fail(w, tt.status, tt.code, tt.message, tt.details...)
			})
			// With -wait too: a refused change is not waited for.
			r := f.run("", "positions", "reduce", "-yes", "-wait", "1m", "pos-a", "0.011")
			wantCode(t, r, 1)
			mustContain(t, "stderr", r.stderr, append([]string{tt.code, tt.message}, tt.want...)...)
			mustNotContain(t, "stdout", r.stdout, "Asked")
			if n := reads(f); n != 1 {
				t.Errorf("position read %d times, want only the one before", n)
			}
		})
	}
}

func TestResizeWaitFollowsUntilBothLegsHaveMoved(t *testing.T) {
	fastPolls(t)
	for action, after := range map[string][2]string{"increase": {"0.511", "0.511"}, "reduce": {"0.489", "0.489"}} {
		before := holding("0.5", "0.5")
		// One leg first: that is not done.
		f := changeAPI(t, before, before, holding(after[0], "0.5"), holding(after[0], after[1]))
		r := f.run("", "positions", action, "-yes", "pos-a", "0.011", "-wait", "1m")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "Position pos-a "+action+"d by 0.011 on each leg, on "+f.srv.URL, "long 0.5 -> "+after[0], "short 0.5 -> "+after[1])
		if n := reads(f); n != 4 {
			t.Errorf("%s: position read %d times, want 4", action, n)
		}
	}
}

func TestResizeWaitExitsOneWhenTheChangeFailsAfterTheAccept(t *testing.T) {
	fastPolls(t)
	before := holding("0.5", "0.5")
	for name, tt := range map[string]struct {
		after Position
		want  string
	}{
		"a leg refused, the other put back": {holding("0.5", "0.5"),
			"size increase of 0.011 failed: short leg: insufficient balance; the long leg was put back"},
		"the legs are left unequal": {holding("0.511", "0.5"),
			"size increase of 0.011 failed: short leg: rejected; the legs are unequal, the long leg was not put back: rejected"},
		"the order guard refused": {holding("0.5", "0.5"),
			"size increase of 0.011 not sent: order guard refused (kill_switch): halted"},
	} {
		t.Run(name, func(t *testing.T) {
			f := changeAPI(t, before, before, saying(tt.after, tt.want))
			r := f.run("", "positions", "increase", "-yes", "-wait", "1m", "pos-a", "0.011")
			wantCode(t, r, 1)
			mustContain(t, "stdout", r.stdout, "On "+f.srv.URL, "was not seen to increase by 0.011: the change failed", "error: "+tt.want,
				"long 0.5 -> "+tt.after.LongFilledBaseQty.String(), "positions show pos-a")
		})
	}
}

func TestResizeWaitExitsOneWhenTheTimeIsUp(t *testing.T) {
	fastPolls(t)
	f := changeAPI(t, holding("0.5", "0.5"))
	r := f.run("", "positions", "increase", "-yes", "-wait", "30ms", "pos-a", "0.011")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "was not seen to increase", "its legs have not both moved after 30ms")
}

func TestResizeWaitOnAPositionThatEndsFails(t *testing.T) {
	fastPolls(t)
	closed := holding("0.5", "0.5")
	closed.Status = PositionStatusClosed
	f := changeAPI(t, holding("0.5", "0.5"), closed)
	r := f.run("", "positions", "reduce", "-yes", "-wait", "1m", "pos-a", "0.011")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "the position is closed")
}

// A message left by an earlier request is not the failure of this one.
func TestResizeWaitDoesNotTakeAnEarlierFailureForItsOwn(t *testing.T) {
	fastPolls(t)
	old := "size increase of 0.011 failed: short leg: insufficient balance"
	before := saying(holding("0.5", "0.5"), old)
	f := changeAPI(t, before, before, before, holding("0.511", "0.511"))
	wantCode(t, f.run("", "positions", "increase", "-yes", "-wait", "1m", "pos-a", "0.011"), 0)

	// And when nothing happens, it is printed as what was there before.
	f = changeAPI(t, before)
	r := f.run("", "positions", "increase", "-yes", "-wait", "30ms", "pos-a", "0.011")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "it said this before this was asked", old)

	// A message about another change is not this one's either.
	f = changeAPI(t, holding("0.5", "0.5"), saying(holding("0.5", "0.5"), "size increase of 0.5 failed: x"), holding("0.511", "0.511"))
	wantCode(t, f.run("", "positions", "increase", "-yes", "-wait", "1m", "pos-a", "0.011"), 0)
}

func TestResizeWaitJSONIsThePositionAsLastRead(t *testing.T) {
	fastPolls(t)
	message := "size reduce of 0.011 failed: long leg: rejected"
	f := changeAPI(t, holding("0.5", "0.5"), saying(holding("0.5", "0.5"), message))
	r := f.run("", "-json", "positions", "reduce", "-yes", "-wait", "1m", "pos-a", "0.011")
	wantCode(t, r, 1)
	var p Position
	if err := json.Unmarshal([]byte(r.stdout), &p); err != nil || p.ErrorMessage != message {
		t.Errorf("stdout is not the position: %v\n%s", err, r.stdout)
	}
	mustContain(t, "stderr", r.stderr, "the change failed", message)
}

// A platform halt, the user's own pause and a missing cap hold back an increase
// and not a reduction; the mode holds both. The request is still made, and position-manager records
// what it did with it.
func TestResizeSaysWhenTheOrderGuardWillRefuse(t *testing.T) {
	missingCaps := guardData("live", false)
	missingCaps["missing_caps"] = []string{"max_leverage"}
	for name, tt := range map[string]struct {
		guard  map[string]any
		action string
		code   int
		want   string
	}{
		"mode off, reducing":          {guardData("off", false), "reduce", 1, "the order guard mode is off"},
		"dry run, increasing":         {guardData("dry_run", false), "increase", 1, "the order guard mode is dry_run"},
		"halted, increasing":          {guardData("live", true), "increase", 1, "this increase will be refused: the platform is halted"},
		"halted, reducing":            {guardData("live", true), "reduce", 0, "the platform HALTED"},
		"paused, increasing":          {pausedGuard("live", false), "increase", 1, "this increase will be refused: you paused your own trading"},
		"paused, reducing":            {pausedGuard("live", false), "reduce", 0, "your trading PAUSED"},
		"a cap unset, increasing":     {missingCaps, "increase", 1, "caps are not set (max_leverage)"},
		"a cap unset, reducing":       {missingCaps, "reduce", 0, "mode live"},
		"everything allows, reducing": {guardData("live", false), "reduce", 0, "mode live"},
	} {
		t.Run(name, func(t *testing.T) {
			f := changeAPI(t, holding("0.5", "0.5"))
			f.onData("GET /v1/order-guard", http.StatusOK, tt.guard)
			r := f.run("y\n", "positions", tt.action, "pos-a", "0.011")
			wantCode(t, r, tt.code)
			mustContain(t, "stderr", r.stderr, tt.want)
			if tt.code == 1 {
				mustContain(t, "stderr", r.stderr, "the size will not change")
			}
			oneChange(t, f, "POST", "/v1/positions/pos-a/size")
		})
	}
}

// ---- add-margin ----

func collateral(long string) Position {
	p := holding("0.5", "0.5")
	p.LongCollateral = decimalOf(long)
	return p
}

// transferOf is the transfer t-1 of 10 on the long leg, as it stands.
func transferOf(state MarginTransferState, why string) MarginTransfer {
	return MarginTransfer{ID: "t-1", Leg: "long", Coin: "USDT", Amount: decimalOf("10"), State: state, Error: why}
}

// transfers is a fake API that lists pos-a's transfers as each of states in
// turn, the last one for good.
func transfers(f *fakeAPI, states ...MarginTransfer) {
	var mu sync.Mutex
	f.on("GET /v1/positions/pos-a/margin-transfers", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply(w, http.StatusOK, []MarginTransfer{states[0]})
		if len(states) > 1 {
			states = states[1:]
		}
	})
}

// preview is what the API expects of amount added to a leg.
func preview(amount string) MarginPreview {
	known := func(v string) decimal.NullDecimal { return decimal.NewNullDecimal(decimalOf(v)) }
	return MarginPreview{
		Coin: "USDT", Amount: decimalOf(amount), FreeBalance: known("100"),
		LiquidationPrice: known("41000"), DistancePct: known("12"),
		ExpectedLiquidationPrice: known("38000"), ExpectedDistancePct: known("30"),
	}
}

// With -to-distance the API names the amount, the question shows it with what it
// is expected to do, and that amount is what is asked for.
func TestAddMarginToADistance(t *testing.T) {
	ready := func(t *testing.T) *fakeAPI {
		f := changeAPI(t, holding("0.5", "0.5"))
		f.onData("GET /v1/positions/pos-a/margin/preview", http.StatusOK, preview("24.156"))
		return f
	}
	f := ready(t)
	r := f.run("n\n", "positions", "add-margin", "pos-a", "-leg", "long", "-to-distance", "30")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "from 12.0% away to 30.0%", "about 38000", "held 100 USDT free", "Add 24.156 USDT", "not confirmed")
	nothingChanged(t, f)
	var asked string
	for _, c := range f.asked() {
		if strings.Contains(c.Path, "/margin/preview") {
			asked = c.Path
		}
	}
	mustContain(t, "preview request", asked, "leg=long", "to_distance_pct=30")

	f = ready(t)
	r = f.run("y\n", "positions", "add-margin", "pos-a", "-leg", "long", "-to-distance", "30")
	wantCode(t, r, 0)
	wantExactBody(t, oneChange(t, f, "POST", "/v1/positions/pos-a/margin"), map[string]any{"leg": "long", "amount": "24.156"})

	f = ready(t)
	for _, args := range [][]string{
		{"-to-distance", "30", "pos-a", "10"},
		{"-to-distance", "0", "pos-a"},
		{"-to-distance", "100", "pos-a"},
		{"-to-distance", "far", "pos-a"},
	} {
		wantCode(t, f.run("y\n", append([]string{"positions", "add-margin", "-leg", "long"}, args...)...), 2)
	}
	nothingChanged(t, f)

	// A refusal of the preview sends nothing.
	f = ready(t)
	f.on("GET /v1/positions/pos-a/margin/preview", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "already_there", "nothing needs adding")
	})
	r = f.run("", "positions", "add-margin", "-yes", "-leg", "long", "-to-distance", "5", "pos-a")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "already_there")
	nothingChanged(t, f)
}

func TestAddMarginAsksFirstWithTheLegAsItIs(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	r := f.run("n\n", "positions", "add-margin", "pos-a", "-leg", "long", "10")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "long leg of position pos-a, on bybit", "collateral 50", "margin ratio 0.08",
		"liquidation price 41000", "Add 10 USDT", f.srv.URL, "not confirmed")
	nothingChanged(t, f)
}

// The amount is named in the coin of the leg's venue (issue #339).
func TestAddMarginNamesTheLegsCoin(t *testing.T) {
	p := holding("0.5", "0.5")
	p.LongExchangeID = "hyperliquid"
	for leg, coin := range map[string]string{"long": "USDC", "short": "USDT"} {
		f := changeAPI(t, p)
		r := f.run("n\n", "positions", "add-margin", "pos-a", "-leg", leg, "10")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "Add 10 "+coin+" of margin")
		nothingChanged(t, f)
	}
}

func TestAddMarginSendsTheAmountAndClaimsNoMore(t *testing.T) {
	for name, args := range map[string][]string{
		"flags first":        {"-leg", "short", "-yes", "pos-a", "12.5"},
		"flags after the ID": {"pos-a", "-leg", "short", "12.5", "-yes"},
	} {
		t.Run(name, func(t *testing.T) {
			f := changeAPI(t, holding("0.5", "0.5"))
			r := f.run("", append([]string{"positions", "add-margin"}, args...)...)
			wantCode(t, r, 0)
			wantExactBody(t, oneChange(t, f, "POST", "/v1/positions/pos-a/margin"), map[string]any{"leg": "short", "amount": "12.5"})
			mustContain(t, "stdout", r.stdout, "Asked position-manager to add 12.5 USDT", "the short leg (okx)", "transfer t-1", "It is not added yet")
		})
	}
}

func TestAddMarginOfNothingOrLessSendsNothing(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	for _, args := range [][]string{
		{"-leg", "long", "pos-a", "0"},
		{"-leg", "long", "pos-a", "-5"},
		{"pos-a", "-leg", "long", "-0.5"},
		{"-leg", "long", "pos-a", "ten"},
		{"-leg", "long", "pos-a"},
		{"pos-a", "10"},
		{"-leg", "both", "pos-a", "10"},
		{"-leg", "long", "-wait", "-1s", "pos-a", "10"},
	} {
		r := f.run("y\n", append([]string{"positions", "add-margin", "-yes"}, args...)...)
		if r.code != 2 {
			t.Errorf("add-margin %v: exit %d, want 2\n%s", args, r.code, r.stderr)
		}
	}
	if got := f.asked(); len(got) != 0 {
		t.Errorf("sent %+v, want nothing", got)
	}
	r := f.run("", "positions", "add-margin", "-leg", "long", "pos-a", "-5")
	mustContain(t, "stderr", r.stderr, "margin can only be added")
}

func TestAddMarginWaitFollowsTheTransferToItsEnd(t *testing.T) {
	fastPolls(t)
	made := transferOf(MarginTransferDone, "")
	made.Before = &MarginFigures{Collateral: decimalOf("50"), LiquidationPrice: decimalOf("41000")}
	made.After = &MarginFigures{Collateral: decimalOf("60"), LiquidationPrice: decimalOf("39000")}

	f := changeAPI(t, collateral("50"))
	transfers(f, transferOf(MarginTransferRequested, ""), transferOf(MarginTransferSending, ""), made)
	r := f.run("", "positions", "add-margin", "-leg", "long", "-yes", "-wait", "1m", "pos-a", "10")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Margin added to the long leg (bybit) of position pos-a on "+f.srv.URL,
		"liquidation price 41000 -> 39000", "collateral 50 -> 60")

	f = changeAPI(t, collateral("50"))
	transfers(f, made)
	r = f.run("", "-json", "positions", "add-margin", "-leg", "long", "-yes", "-wait", "1m", "pos-a", "10")
	wantCode(t, r, 0)
	var got struct {
		ID       string         `json:"id"`
		Transfer MarginTransfer `json:"margin_transfer"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.ID != "pos-a" || got.Transfer.State != MarginTransferDone {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
}

func TestAddMarginWaitExitsOneWhenTheTransferIsNotMade(t *testing.T) {
	fastPolls(t)
	for name, tt := range map[string]struct {
		end       MarginTransfer
		want, not []string
	}{
		"failed": {
			transferOf(MarginTransferFailed, "insufficient balance"),
			[]string{"the transfer failed", "error: insufficient balance"}, []string{"check the leg at the venue"},
		},
		"unknown": {
			transferOf(MarginTransferUnknown, "context deadline exceeded"),
			[]string{"it is not known whether the margin was added", "check the leg at the venue", "-after-unknown t-1 pos-a 10"}, nil,
		},
		"not ended": {
			transferOf(MarginTransferSending, ""),
			[]string{"the transfer has not ended after 30ms", "see it before you add again"}, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := changeAPI(t, collateral("50"))
			transfers(f, tt.end)
			r := f.run("", "positions", "add-margin", "-leg", "long", "-yes", "-wait", "30ms", "pos-a", "10")
			wantCode(t, r, 1)
			mustContain(t, "stdout", r.stdout, append(tt.want, "On "+f.srv.URL, "was not seen to reach")...)
			mustNotContain(t, "stdout", r.stdout, append(tt.not, "Margin added")...)
		})
	}
}

// After a transfer that may or may not have been made, the operator names it.
func TestAddMarginAfterAnUnknownTransfer(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.on("POST /v1/positions/pos-a/margin", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "margin_transfer_unknown", "add again naming it in after_unknown (t-0)")
	})
	r := f.run("", "positions", "add-margin", "-leg", "long", "-yes", "pos-a", "10")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "t-0", "-after-unknown")

	f = changeAPI(t, holding("0.5", "0.5"))
	r = f.run("", "positions", "add-margin", "-leg", "long", "-yes", "-after-unknown", "t-0", "pos-a", "10")
	wantCode(t, r, 0)
	wantExactBody(t, oneChange(t, f, "POST", "/v1/positions/pos-a/margin"),
		map[string]any{"leg": "long", "amount": "10", "after_unknown": "t-0"})
}

func TestAddMarginSaysWhenTheModeSendsNothing(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("off", false))
	r := f.run("", "positions", "add-margin", "-leg", "long", "-yes", "pos-a", "10")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "the order guard mode is off", "no margin will be added")

	// The kill switch does not hold margin back.
	f = changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", true))
	wantCode(t, f.run("", "positions", "add-margin", "-leg", "long", "-yes", "pos-a", "10"), 0)
}

func TestShowListsTheMarginTransfers(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/positions/pos-a/orders", http.StatusOK, []ExchangeOrder{})
	transfers(f, transferOf(MarginTransferUnknown, "no reply"))
	r := f.run("", "positions", "show", "pos-a")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Margin transfers:", "long  10 USDT  unknown", "(t-1): no reply")
}

func TestShowPrintsTheMarginOfEachLeg(t *testing.T) {
	f := changeAPI(t, holding("0.5", "0.5"))
	f.onData("GET /v1/positions/pos-a/orders", http.StatusOK, []ExchangeOrder{})
	r := f.run("", "positions", "show", "pos-a")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "long collateral 50, ratio 0.08; short collateral 70, ratio -")
}

// ---- delete ----

func TestDeleteRemovesAPendingPosition(t *testing.T) {
	f := changeAPI(t, at(PositionStatusPending))
	r := f.run("y\n", "positions", "delete", "pos-a")
	wantCode(t, r, 0)
	oneChange(t, f, "DELETE", "/v1/positions/pos-a")
	mustContain(t, "stderr", r.stderr, "sends no order and closes nothing", "Delete position pos-a", "pending", f.srv.URL)
	mustContain(t, "stdout", r.stdout, "Deleted position pos-a", f.srv.URL)

	f = changeAPI(t, at(PositionStatusPending))
	r = f.run("", "-json", "positions", "delete", "pos-a", "-yes")
	wantCode(t, r, 0)
	var got map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["position_id"] != "pos-a" || got["deleted"] != true {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
}

func TestDeleteWithoutAYesSendsNothing(t *testing.T) {
	for _, answer := range []string{"n\n", ""} {
		f := changeAPI(t, at(PositionStatusPending))
		wantCode(t, f.run(answer, "positions", "delete", "pos-a"), 1)
		nothingChanged(t, f)
	}
	f := changeAPI(t, at(PositionStatusPending))
	wantCode(t, f.run("", "-json", "positions", "delete", "pos-a"), 2)
	wantCode(t, f.run("", "positions", "delete"), 2)
	nothingChanged(t, f)
}

func TestDeleteOfAPositionThatIsNotPendingFails(t *testing.T) {
	for _, status := range []PositionStatus{PositionStatusOpening, PositionStatusOpen, PositionStatusClosed, PositionStatusFailed} {
		f := changeAPI(t, at(status))
		message := "only pending positions can be deleted, current: " + string(status)
		f.on("DELETE /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusConflict, "invalid_status", message)
		})
		r := f.run("", "positions", "delete", "-yes", "pos-a")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "invalid_status", message)
		mustNotContain(t, "stdout", r.stdout, "Deleted")
	}
}
