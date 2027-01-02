package gembocli

// What the CLI does when the order guard would not let a request through.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// guardRefusals are the guards under which position-manager would only fail a
// new position.
func guardRefusals() map[string]map[string]any {
	unset := guardData("live", false)
	unset["missing_caps"] = []string{"max_leverage"}
	haltedBeforeAnySettings := guardData("live", true)
	haltedBeforeAnySettings["settings"] = nil
	return map[string]map[string]any{
		"mode off":                   guardData("off", false),
		"kill switch":                guardData("live", true),
		"kill switch in dry run":     guardData("dry_run", true),
		"kill switch, never started": haltedBeforeAnySettings,
		"a cap not set":              unset,
		"your trading paused":        pausedGuard("live", false),
	}
}

func TestOpenCreatesNothingTheGuardWouldRefuse(t *testing.T) {
	for name, guard := range guardRefusals() {
		for _, args := range [][]string{openArgs, append([]string{"-json"}, openArgs...)} {
			f := openAPI(t, "live", true)
			f.onData("GET /v1/order-guard", http.StatusOK, guard)
			r := f.run("y\n", append(append([]string{}, args...), "-yes")...)
			wantCode(t, r, 1)
			mustContain(t, name, r.stdout+r.stderr, "order guard:")
			if got := createCalls(f); len(got) != 0 {
				t.Errorf("%s: a position was created", name)
			}
			if args[0] == "-json" {
				var out map[string]any
				if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out["position"] != nil {
					t.Errorf("%s: json = %s (%v)", name, r.stdout, err)
				}
			}
		}
	}
}

// The API takes no open while position-manager is not listening, so none is
// asked for. When that cannot be told, the API still decides.
func TestOpenCreatesNothingWhilePositionManagerIsNotListening(t *testing.T) {
	for _, args := range [][]string{openArgs, append([]string{"-json"}, openArgs...)} {
		f := openAPI(t, "live", true)
		guard := guardData("live", false)
		guard["position_manager_listening"] = false
		f.onData("GET /v1/order-guard", http.StatusOK, guard)
		r := f.run("y\n", append(append([]string{}, args...), "-yes")...)
		wantCode(t, r, 1)
		mustContain(t, "output", r.stdout+r.stderr, "position-manager: not listening")
		if got := createCalls(f); len(got) != 0 {
			t.Errorf("%v: a position was created", args)
		}
	}
	for _, listening := range []any{true, nil} {
		f := openAPI(t, "live", true)
		guard := guardData("live", false)
		guard["position_manager_listening"] = listening
		f.onData("GET /v1/order-guard", http.StatusOK, guard)
		wantCode(t, f.run("", append(append([]string{}, openArgs...), "-yes")...), 0)
		if got := createCalls(f); len(got) != 1 {
			t.Errorf("listening %v: %d positions created, want 1", listening, len(got))
		}
	}
}

func TestGuardSaysWhetherPositionManagerListens(t *testing.T) {
	for want, listening := range map[string]any{
		"manager       listening for requests": true,
		"manager       NOT LISTENING":          false,
		"manager       unknown":                nil,
	} {
		f := newFakeAPI(t)
		guard := guardData("live", false)
		guard["position_manager_listening"] = listening
		f.onData("GET /v1/order-guard", http.StatusOK, guard)
		r := f.run("", "guard")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, want)
	}
}

// A dry run is what records the orders, and an unreadable guard leaves the
// decision to position-manager.
func TestOpenStillCreatesForADryRunOrAnUnreadableGuard(t *testing.T) {
	dryRun := openAPI(t, "dry_run", true)
	unreadable := openAPI(t, "live", true)
	unreadable.on("GET /v1/order-guard", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "order_guard_unavailable", "needs a database")
	})
	for name, f := range map[string]*fakeAPI{"dry run": dryRun, "unreadable": unreadable} {
		r := f.run("", append(append([]string{}, openArgs...), "-yes")...)
		wantCode(t, r, 0)
		if got := createCalls(f); len(got) != 1 {
			t.Errorf("%s: %d positions created, want 1", name, len(got))
		}
	}
}

func TestCloseFailsWhenTheModeSendsNothing(t *testing.T) {
	for _, mode := range []string{"off", "dry_run"} {
		f := positionsAPI(t, PositionStatusOpen)
		f.onData("GET /v1/order-guard", http.StatusOK, guardData(mode, false))

		r := f.run("", "positions", "close", "pos-a")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "mode is "+mode, "nothing will be sent", "will not be closed")
		mustNotContain(t, "stdout", r.stdout, "It is closed when")
		// Asked all the same: in dry_run that is what records the orders.
		if got := closeCalls(f); len(got) != 1 {
			t.Errorf("%s: close calls = %v, want 1", mode, got)
		}
	}
}

func TestFlattenFailsWhenTheModeSendsNothing(t *testing.T) {
	for _, mode := range []string{"off", "dry_run"} {
		f := positionsAPI(t, PositionStatusOpen, PositionStatusPartiallyOpen, PositionStatusClosing)
		f.onData("GET /v1/order-guard", http.StatusOK, guardData(mode, false))

		r := f.run("y\n", "flatten")
		wantCode(t, r, 1)
		mustContain(t, "stdout", r.stdout, "3 needing attention",
			"pos-a BTC/USDT:USDT: close requested (the order guard mode is "+mode)
		// The warning comes before the question it bears on.
		warned, asked := strings.Index(r.stderr, "no position will be closed"), strings.Index(r.stderr, "[y/N]")
		if warned < 0 || asked < warned {
			t.Errorf("%s: stderr = %q, want the warning before the question", mode, r.stderr)
		}
		if got := closeCalls(f); len(got) != 2 {
			t.Errorf("%s: close calls = %v, want 2", mode, got)
		}

		var results []flattenResult
		r = f.run("", "-json", "flatten", "-yes")
		wantCode(t, r, 1)
		if err := json.Unmarshal([]byte(r.stdout), &results); err != nil || len(results) != 3 {
			t.Fatalf("%s: json = %s (%v)", mode, r.stdout, err)
		}
		for _, got := range results {
			if !strings.Contains(got.Error, "nothing will be sent") {
				t.Errorf("%s: %+v does not say nothing is sent", mode, got)
			}
		}
	}
}

// A kill switch never holds a close back.
func TestAHaltDoesNotFailAClose(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", true))
	wantCode(t, f.run("", "positions", "close", "pos-a"), 0)
	wantCode(t, f.run("", "flatten", "-yes"), 0)
}

// Not knowing the mode is said, and stands in the way of nothing.
func TestAnUnknownModeDoesNotStopAClose(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen)
	f.on("GET /v1/order-guard", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "order_guard_unavailable", "needs a database")
	})
	for _, args := range [][]string{{"positions", "close", "pos-a"}, {"flatten", "-yes"}} {
		r := f.run("", args...)
		wantCode(t, r, 0)
		mustContain(t, "stderr", r.stderr, "could not be read", "unknown")
	}
	if got := closeCalls(f); len(got) != 2 {
		t.Errorf("close calls = %v, want 2", got)
	}
}

func TestShowCountsStepsOnlyForASteppedOpen(t *testing.T) {
	for _, tc := range []struct {
		total int
		want  bool
	}{{0, false}, {1, false}, {3, true}} {
		f := newFakeAPI(t)
		f.onData("GET /v1/positions/pos-1", http.StatusOK, Position{ID: "pos-1", Status: PositionStatusOpen, StepsTotal: tc.total})
		f.onData("GET /v1/positions/pos-1/orders", http.StatusOK, []ExchangeOrder{})
		r := f.run("", "positions", "show", "pos-1")
		wantCode(t, r, 0)
		if got := strings.Contains(r.stdout, "step 0 of"); got != tc.want {
			t.Errorf("%d steps: stdout shows steps = %t, want %t\n%s", tc.total, got, tc.want, r.stdout)
		}
	}
}

func TestShowDoesNotCallAFailedCloseClosed(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/pos-1", http.StatusOK, Position{
		ID: "pos-1", Status: PositionStatusPartiallyOpen,
		CloseReason: CloseReasonFailed, ErrorMessage: "close failed: short leg: the venue says no",
	})
	f.onData("GET /v1/positions/pos-1/orders", http.StatusOK, []ExchangeOrder{})
	r := f.run("", "positions", "show", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "partially_open", "close failed: short leg")
	mustNotContain(t, "stdout", r.stdout, "closed by")
}

// A leg the venue closed by itself is named, on an open position too, where
// auto-close is off and nothing else says why its partner is alone (issue #221).
func TestShowNamesWhatTheVenueTook(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/pos-1", http.StatusOK, Position{
		ID: "pos-1", Status: PositionStatusOpen, LongExchangeID: "bybit", ShortExchangeID: "okx",
		Liquidations: []LegLiquidation{
			{Leg: "long", Kind: "liquidation", At: at, Whole: true},
			{Leg: "short", Kind: "adl", At: at},
		},
	})
	f.onData("GET /v1/positions/pos-1/orders", http.StatusOK, []ExchangeOrder{})

	r := f.run("", "positions", "show", "pos-1")

	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"venue took  the long leg on bybit (liquidation), 2026-12-01T10:00:00Z",
		"venue took  part of the short leg on okx (adl), 2026-12-01T10:00:00Z")
}
