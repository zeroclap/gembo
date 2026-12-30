package e2eprivate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

func specOf(suites ...string) Spec {
	s := DefaultSpec()
	s.Suites = suites
	return s
}

func named(s Spec) Spec {
	s.SuitesNamed = true
	return s
}

// steps returns the steps of a report whose label contains every part.
func steps(rep Report, parts ...string) []Step {
	var out []Step
	for _, s := range rep.Steps {
		l := label(s)
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(l, p)
		}
		if ok {
			out = append(out, s)
		}
	}
	return out
}

// expectFail checks that a step matching parts failed, and returns it.
func expectFail(t *testing.T, rep Report, parts ...string) Step {
	t.Helper()
	for _, s := range steps(rep, parts...) {
		if s.Status == StatusFail {
			return s
		}
	}
	t.Fatalf("no failed step matches %v; the report:\n%s", parts, summary(rep))
	return Step{}
}

func summary(rep Report) string {
	var b strings.Builder
	rep.WriteSummary(&b)
	return b.String()
}

func runIn(w *world, spec Spec) Report {
	return Run(context.Background(), w.env(), spec)
}

func TestRunPassesWhenEverythingWorks(t *testing.T) {
	w := newWorld()
	rep := runIn(w, specOf(SuiteOpenClose, SuiteArmed, SuiteRules, SuiteAutoPaths, SuiteNegative))

	if !rep.Passed() {
		t.Fatalf("a working system did not pass:\n%s", summary(rep))
	}
	if !w.allFlat() || !rep.Flat() {
		t.Error("an account is not flat after a passing run")
	}
	if len(rep.Selected) != len(DefaultSpec().AllPairs()) {
		t.Errorf("selected %v, want a market for each pair of venues", rep.Selected)
	}
	// Only the monitor's target and stop-loss path is skipped: the fake's monitor
	// closes by the max hold, which a target cannot be forced to precede.
	var skipped []string
	for _, s := range rep.Steps {
		if s.Status == StatusSkip {
			skipped = append(skipped, label(s))
		}
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], "target or stop-loss path") {
		t.Errorf("skipped %v, want only the target or stop-loss path", skipped)
	}
	if w.mode != orderguard.ModeLive {
		t.Errorf("the stack was left in mode %q", w.mode)
	}
	// The rules suite restarts it live, under an order stopped half way.
	if want := []orderguard.Mode{orderguard.ModeLive, orderguard.ModeDryRun, orderguard.ModeLive}; !slices.Equal(w.restarts, want) {
		t.Errorf("position-manager restarts %v, want %v", w.restarts, want)
	}
	for _, req := range w.creates {
		if req.Leverage != testLeverage {
			t.Errorf("a position was asked for at leverage %d, want %d", req.Leverage, testLeverage)
		}
		if req.Quantity.IsZero() {
			t.Error("a position was asked for with no size")
		}
	}
	// One funding and one spread position per pair, the reactor and monitor tests,
	// and the negative suite's: over the cap, one to close under the kill switch,
	// that open, dry_run.
	if len(w.creates) < 3*2+2+4 {
		t.Errorf("%d positions were asked for, want at least %d", len(w.creates), 3*2+2+4)
	}
}

func TestSameSizeOnBothLegsAndEveryVenue(t *testing.T) {
	w := newWorld()
	rep := runIn(w, specOf(SuiteOpenClose))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	qty := w.creates[0].Quantity
	for _, req := range w.creates {
		if !req.Quantity.Equal(qty) {
			t.Errorf("order size %s differs from %s: the same size is used on every venue", req.Quantity, qty)
		}
		value := req.Quantity.Mul(decimal.RequireFromString("8"))
		if value.LessThan(decimal.RequireFromString("5.5")) || value.GreaterThan(decimal.NewFromInt(12)) {
			t.Errorf("an order worth about %s is outside the 5.50 to 12 range", value)
		}
	}
}

func TestNamedSuiteThatCannotTestItsPathFails(t *testing.T) {
	// The fake's monitor closes by the max hold: the target and stop-loss path
	// was not tested, which is a skip, and a skip of a named suite fails.
	w := newWorld()
	rep := runIn(w, named(specOf(SuiteAutoPaths)))
	s := expectFail(t, rep, "target or stop-loss path")
	if !strings.Contains(s.Detail, "named") {
		t.Errorf("detail %q does not say that the suite was named", s.Detail)
	}
	if rep.Passed() {
		t.Error("a named suite with a skipped path passed")
	}
	if !w.allFlat() {
		t.Error("not flat")
	}
}

func TestSpreadMonitorReachingTheTargetIsTested(t *testing.T) {
	w := newWorld()
	w.f.monitorReason = domain.CloseReasonTargetReached
	rep := runIn(w, named(specOf(SuiteAutoPaths)))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	if s := steps(rep, "target or stop-loss path"); len(s) != 1 || s[0].Status != StatusPass {
		t.Errorf("got %+v, want one passing step", s)
	}
}

// The retry has to carry thresholds from the new quotes: the old ones are still
// met, and the API refuses them however often they are sent.
func TestSpreadThresholdMetByTheMarketIsAskedAgain(t *testing.T) {
	w := newWorld()
	w.f.thresholdMetOnce = true
	rep := runIn(w, specOf(SuiteAutoPaths))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
}

func TestSpreadThresholdsAreFromTheExitSpread(t *testing.T) {
	w := newWorld()
	runIn(w, specOf(SuiteOpenClose))
	// The market: long on the cheaper venue. Exit spread = short ask - long bid.
	for _, req := range w.creates {
		if req.Target.IsZero() {
			continue
		}
		if !req.Target.LessThan(req.StopLoss) {
			t.Errorf("target %s is not below the stop %s", req.Target, req.StopLoss)
		}
		// The fake's prices rise in this order.
		rank := map[string]int{"bybit": 0, "binance": 1, "okx": 2, "aster": 3}
		if rank[req.Long] >= rank[req.Short] {
			t.Errorf("long %s short %s: a spread position is long where the price is lower", req.Long, req.Short)
		}
	}
}

func TestFundingSuiteHoldsThroughTheSettlement(t *testing.T) {
	w := newWorld()
	w.settleIn = 4 * time.Minute
	rep := runIn(w, named(specOf(SuiteFunding)))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	if s := steps(rep, "funding recorded"); len(s) != 1 || s[0].Status != StatusPass {
		t.Errorf("got %+v", s)
	}
	if !slices.Contains(w.commands, "positions funding") {
		t.Error("the run never ran gembo positions funding")
	}
	if rep.Selected["bybit/binance (funding)"] == "" && len(rep.Selected) == 0 {
		t.Errorf("the funding market is not in the report: %v", rep.Selected)
	}
}

func TestFundingSuiteFailsWhenNoPaymentIsRecorded(t *testing.T) {
	w := newWorld()
	w.settleIn = 4 * time.Minute
	w.f.noFundingPay = true
	rep := runIn(w, named(specOf(SuiteFunding)))
	expectFail(t, rep, "funding recorded")
	if !rep.Flat() || !w.allFlat() {
		t.Error("the position held through the settlement was not closed")
	}
}

func TestFundingSuiteWithNoSettlementSoonIsSkippedNeverPassed(t *testing.T) {
	w := newWorld() // the settlement is 30 minutes away
	rep := runIn(w, specOf(SuiteFunding))
	for _, s := range steps(rep, "funding") {
		if s.Status == StatusPass {
			t.Errorf("a funding step passed without a settlement: %+v", s)
		}
	}
	if s := steps(rep, "funding", "market"); len(s) != 1 || s[0].Status != StatusSkip {
		t.Errorf("got %+v, want one skipped step", s)
	}
	if len(w.creates) != 0 {
		t.Error("a position was opened with no settlement to hold through")
	}

	rep = runIn(newWorld(), named(specOf(SuiteFunding)))
	expectFail(t, rep, "funding", "market")
}

func TestLeftoverPositionFailsTheRunAndIsNotClosed(t *testing.T) {
	w := newWorld()
	w.held["okx"] = append(w.held["okx"], heldLeg("DOGE/USDT:USDT"))
	rep := runIn(w, specOf(SuiteOpenClose))
	expectFail(t, rep, "no open position")
	if rep.Passed() || rep.Aborted == "" {
		t.Errorf("the run went on:\n%s", summary(rep))
	}
	if len(w.creates) != 0 || len(w.venueOps) != 0 {
		t.Errorf("something was sent: %v %v", w.creates, w.venueOps)
	}
	if len(w.held["okx"]) != 1 {
		t.Error("a position that was not this run's was closed")
	}
	if rep.Flat() {
		t.Error("an account that holds a position was reported flat")
	}
}

func TestCloseLeftoversClosesThemAndGoesOn(t *testing.T) {
	w := newWorld()
	w.held["okx"] = append(w.held["okx"], heldLeg("DOGE/USDT:USDT"))
	spec := specOf(SuiteOpenClose)
	spec.CloseLeftovers = true
	rep := runIn(w, spec)
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	if !slices.Contains(w.venueOps, "flatten okx") {
		t.Errorf("the leftover was not closed: %v", w.venueOps)
	}
}

func TestStartChecksNameNoAmounts(t *testing.T) {
	w := newWorld()
	w.free["binance"] = decimal.RequireFromString("3.21")
	rep := runIn(w, specOf(SuiteOpenClose))
	s := expectFail(t, rep, "free balance")
	if strings.Contains(s.Detail, "3.21") || strings.Contains(summary(rep), "3.21") {
		t.Errorf("the balance is in the report: %q", s.Detail)
	}
	if len(w.creates) != 0 {
		t.Error("an order was sent from an account with too little")
	}

	w = newWorld()
	w.f.balanceReadFails = true
	expectFail(t, runIn(w, specOf(SuiteOpenClose)), "free balance")
}

func TestNothingPassesTheRulesSendsNothing(t *testing.T) {
	w := newWorld()
	w.lowVolume = map[string]bool{"bybit": true, "binance": true, "okx": true}
	rep := runIn(w, specOf(SuiteOpenClose))
	if rep.Passed() || rep.Aborted == "" {
		t.Errorf("a run with no market passed:\n%s", summary(rep))
	}
	if len(w.creates) != 0 {
		t.Error("an order was sent with no market that passes the rules")
	}
}

func TestPairsModes(t *testing.T) {
	// One venue's market fails the volume rule: only the pair of the other two
	// has one.
	w := newWorld()
	w.lowVolume = map[string]bool{"okx": true}

	spec := specOf(SuiteOpenClose)
	spec.Pairs = PairsOne
	rep := runIn(w, spec)
	if !rep.Passed() || len(rep.Selected) != 1 {
		t.Errorf("pairs one: %v\n%s", rep.Selected, summary(rep))
	}

	w = newWorld()
	w.lowVolume = map[string]bool{"okx": true}
	spec.Pairs = PairsCover
	rep = runIn(w, spec)
	if rep.Passed() || rep.Aborted == "" || len(w.creates) != 0 {
		t.Errorf("pairs cover with okx out of reach did not stop before sending:\n%s", summary(rep))
	}

	w = newWorld()
	w.lowVolume = map[string]bool{"okx": true}
	spec.Pairs = PairsAll
	rep = runIn(w, spec)
	expectFail(t, rep, "select", "okx") // a pair with no market is named, not skipped
}

func TestSymbolRestrictsTheSelection(t *testing.T) {
	w := newWorld()
	spec := specOf(SuiteOpenClose)
	spec.Symbol = "NOPE/USDT:USDT"
	rep := runIn(w, spec)
	if rep.Passed() || len(w.creates) != 0 {
		t.Errorf("a symbol that does not exist traded:\n%s", summary(rep))
	}
	spec.Symbol = fakeSymbol
	if rep := runIn(newWorld(), spec); !rep.Passed() {
		t.Errorf("a symbol that passes the rules did not run:\n%s", summary(rep))
	}
}

func TestStackNotReadyStopsBeforeAnyOrder(t *testing.T) {
	for name, f := range map[string]func(*world){
		"not listening":   func(w *world) { w.f.listenNever = true },
		"dry run":         func(w *world) { w.mode = orderguard.ModeDryRun },
		"a path off":      func(w *world) { w.f.autoPathsOff = true },
		"a different cap": func(w *world) { w.f.capOver = true },
		"kill switch on":  func(w *world) { w.halted = true },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			f(w)
			w.env()
			rep := Run(context.Background(), w.env(), specOf(SuiteOpenClose))
			if rep.Passed() || len(w.creates) != 0 {
				t.Errorf("went on with a stack that is not ready:\n%s", summary(rep))
			}
			expectFail(t, rep, "order guard live")
		})
	}
}

// Each fault breaks one thing; the run must fail at the step that checks it, and
// every account must end flat anyway.
func TestFaultsFailTheRightStepAndTheCleanupFlattens(t *testing.T) {
	tests := []struct {
		name   string
		fault  func(*world)
		suites []string
		step   []string
	}{
		{"a leg missing at the venue", func(w *world) { w.f.noVenueHold = "okx" }, []string{SuiteOpenClose}, []string{"legs at the venues"}},
		{"an order without an ID", func(w *world) { w.f.noOrderID = true }, []string{SuiteOpenClose}, []string{"orders recorded"}},
		{"a close that leaves the leg", func(w *world) { w.f.closeLeaves = "bybit" }, []string{SuiteOpenClose}, []string{"accounts flat"}},
		{"a P&L that never completes", func(w *world) { w.f.pnlIncomplete = true }, []string{SuiteOpenClose}, []string{"P&L"}},
		{"a ledger that differs", func(w *world) { w.f.reconDiffers = true }, []string{SuiteOpenClose}, []string{"ledger reconciliation"}},
		{"a ledger never read", func(w *world) { w.f.reconNever = true }, []string{SuiteOpenClose}, []string{"ledger reconciliation"}},
		{"an account that does not add up", func(w *world) { w.f.accountsDiffer = true }, []string{SuiteOpenClose}, []string{"account equity"}},
		{"an account of one position that does not add up", func(w *world) { w.f.accountsDiffer = true }, []string{SuiteArmed}, []string{"account equity"}},
		{"the reactor not closing the other leg", func(w *world) { w.f.autoCloseOff = true }, []string{SuiteAutoPaths}, []string{"other leg closed"}},
		{"the monitor not closing", func(w *world) { w.f.monitorOff = true }, []string{SuiteAutoPaths}, []string{"spread monitor", "closes the position"}},
		{"a guard that refuses nothing", func(w *world) { w.f.guardAllowsAll = true }, []string{SuiteNegative}, []string{"is refused"}},
		{"a max impact that is not checked", func(w *world) { w.f.impactIgnored = true }, []string{SuiteNegative}, []string{"over the max impact"}},
		{"a limited open with no predicted fill", func(w *world) { w.f.noPrediction = true }, []string{SuiteOpenClose}, []string{"funding P&L"}},
		{"books read with no max impact", func(w *world) { w.f.predictsAlways = true }, []string{SuiteOpenClose}, []string{"spread P&L"}},
		{"a kill switch that cannot be cleared", func(w *world) { w.f.resumeFails = true }, []string{SuiteNegative}, []string{"kill switch off again"}},
		{"a restart into dry_run that fails", func(w *world) { w.f.restartFails = orderguard.ModeDryRun }, []string{SuiteNegative}, []string{"in dry_run"}},

		// A gembo command that exits non-zero fails the step that ran it.
		{"gembo failing the preflight", gemboFails("positions preflight"), []string{SuiteOpenClose}, []string{"preflight agrees"}},
		{"gembo failing to open", gemboFails("positions open"), []string{SuiteOpenClose}, []string{"funding open"}},
		{"gembo failing to wait", gemboFails("positions wait"), []string{SuiteOpenClose}, []string{"funding open"}},
		{"gembo failing to show", gemboFails("positions show"), []string{SuiteOpenClose}, []string{"funding orders recorded"}},
		{"gembo failing to list", gemboFails("positions list"), []string{SuiteOpenClose}, []string{"funding listed as open"}},
		{"gembo failing to close", gemboFails("positions close"), []string{SuiteOpenClose}, []string{"funding close"}},
		{"gembo failing to read the P&L", gemboFails("pnl show"), []string{SuiteOpenClose}, []string{"funding P&L"}},
		{"gembo failing to reconcile", gemboFails("pnl reconcile"), []string{SuiteOpenClose}, []string{"ledger reconciliation"}},
		{"gembo failing to compare the equity", gemboFails("pnl equity"), []string{SuiteOpenClose}, []string{"account equity"}},
		{"gembo failing to read the guard", gemboFails("guard"), []string{SuiteOpenClose}, []string{"order guard live"}},
		{"gembo failing to halt", gemboFails("halt"), []string{SuiteNegative}, []string{"kill switch on"}},
		{"gembo failing to resume", gemboFails("resume"), []string{SuiteNegative}, []string{"kill switch off again"}},
		{"gembo failing to read the markets", gemboFails("markets"), []string{SuiteOpenClose}, []string{"market data"}},
		{"gembo failing to read the tickers", gemboFails("tickers"), []string{SuiteOpenClose}, []string{"market data"}},
		{"gembo failing to read the funding rates", gemboFails("funding-rates"), []string{SuiteOpenClose}, []string{"market data"}},
		{"gembo failing to list the funding payments", func(w *world) { w.settleIn, w.f.gemboFails = 4*time.Minute, "positions funding" }, []string{SuiteFunding}, []string{"funding recorded"}},
		{"gembo exiting 0 for a refusal that did not come", func(w *world) { w.f.guardAllowsAll, w.f.gemboExitsZero = true, "positions wait" }, []string{SuiteNegative}, []string{"is refused"}},
		{"gembo exiting 1 after printing what looks right", func(w *world) { w.f.gemboExitsOne = "positions show" }, []string{SuiteOpenClose}, []string{"orders recorded"}},
		{"gembo exiting 1 for a ledger that matches", func(w *world) { w.f.gemboExitsOne = "pnl reconcile" }, []string{SuiteOpenClose}, []string{"ledger reconciliation"}},
		{"gembo exiting 0 for a wait that ran out", func(w *world) { w.f.monitorOff, w.f.gemboExitsZero = true, "positions wait" }, []string{SuiteAutoPaths}, []string{"spread monitor", "closes the position"}},

		// What gembo prints is checked against the venue and against itself.
		{"gembo saying closed while the venues hold the position", func(w *world) { w.f.gemboSaysClosed = true }, []string{SuiteOpenClose}, []string{"accounts flat"}},
		{"gembo not listing an open position", func(w *world) { w.f.gemboListsNothing = true }, []string{SuiteOpenClose}, []string{"listed as open"}},
		{"gembo opening under the kill switch", func(w *world) { w.f.gemboIgnoresKillSwitch = true }, []string{SuiteNegative}, []string{"gembo will not open"}},
		{"a deal without the operator's close", func(w *world) { w.f.dealLosesClose = true }, []string{SuiteOpenClose}, []string{"deal recorded"}},
		{"a deal holding another offer than was sent", func(w *world) { w.f.dealHoldsAnother = true }, []string{SuiteOpenClose}, []string{"deal recorded"}},
		{"gembo failing to show the deal", gemboFails("deals show"), []string{SuiteOpenClose}, []string{"deal recorded"}},
		{"gembo failing an open that went through", func(w *world) { w.f.gemboLosesOpenReply = true }, []string{SuiteOpenClose}, []string{"funding open"}},

		// Armed entry (issue #216).
		{"an armed deal that never enters", func(w *world) { w.f.armedNeverEnters = true }, []string{SuiteArmed}, []string{"entry triggers and opens"}},
		{"an armed deal entering with its edge unmet", func(w *world) { w.f.armedIgnoresEdge = true }, []string{SuiteArmed}, []string{"waits while the edge is not met"}},
		{"a cancel that leaves the deal armed", func(w *world) { w.f.armedCancelKeeps = true }, []string{SuiteArmed}, []string{"waits while the edge is not met"}},
		{"an armed entry recorded as the operator's", func(w *world) { w.f.armedByOperator = true }, []string{SuiteArmed}, []string{"armed deal recorded"}},
		{"an armed order without an ID", func(w *world) { w.f.noOrderID = true }, []string{SuiteArmed}, []string{"armed orders recorded"}},
		{"armed entry switched off", func(w *world) { w.f.armedSwitchedOff = true }, []string{SuiteArmed}, []string{"order guard live"}},
		{"gembo failing to arm", gemboFails("deals arm"), []string{SuiteArmed}, []string{"waits while the edge is not met"}},
		{"gembo failing to list the opportunities", gemboFails("opportunities funding"), []string{SuiteArmed}, []string{"the pair is listed"}},

		// Entry and exit by rules (issue #362).
		{"exit rules switched off", func(w *world) { w.f.exitSwitchedOff = true }, []string{SuiteRules}, []string{"order guard live"}},
		{"a rule that does not hold sending", func(w *world) { w.f.rulesEnterAnyway = true }, []string{SuiteRules}, []string{"waits while the rule does not hold"}},
		{"an order that never enters", func(w *world) { w.f.rulesNeverEnter = true }, []string{SuiteRules}, []string{"enters once the changed rule holds"}},
		{"an exit rule that never fires", func(w *world) { w.f.rulesNeverExit = true }, []string{SuiteRules}, []string{"exits by the rule that holds"}},
		{"an exit counted for another rule", func(w *world) { w.f.wrongExitRule = true }, []string{SuiteRules}, []string{"exits by the rule that holds"}},
		{"a cap that does not hold a chunk", func(w *world) { w.f.legCapIgnored = true }, []string{SuiteRules}, []string{"the cap holds the third"}},
		{"a restart that sends again", func(w *world) { w.f.restartResends = true }, []string{SuiteRules}, []string{"a restart sends nothing again"}},
		{"a cancel that changes nothing", func(w *world) { w.f.ruleCancelKeeps = true }, []string{SuiteRules}, []string{"cancelling the entry"}},
		{"an order that does not expire", func(w *world) { w.f.expiryIgnored = true }, []string{SuiteRules}, []string{"expires with what entered"}},
		{"an expiry told as a failure", func(w *world) { w.f.wrongEndReason = domain.WorkExpired }, []string{SuiteRules}, []string{"expires with what entered"}},
		{"a stop-loss that is not acted on", func(w *world) { w.f.stopLossIgnored = true }, []string{SuiteRules}, []string{"closes on the stop-loss"}},
		{"a max hold that is not acted on", func(w *world) { w.f.maxHoldIgnored = true }, []string{SuiteRules}, []string{"closes on the max hold"}},
		{"an entry order the log does not finish", func(w *world) { w.f.logDropsOrder = "open long" }, []string{SuiteRules}, []string{"entry rebuilt from the log"}},
		{"an exit order the log does not finish", func(w *world) { w.f.logDropsOrder = "close short" }, []string{SuiteRules}, []string{"exit rebuilt from the log"}},
		{"an end the log does not have", func(w *world) { w.f.logNoEnd = true }, []string{SuiteRules}, []string{"rebuilt from the log"}},
		{"a deal that says nothing of its rules", func(w *world) { w.f.traceLosesRules = true }, []string{SuiteRules}, []string{"deal recorded"}},
		{"gembo failing to arm rules", gemboFails("deals arm"), []string{SuiteRules}, []string{"waits while the rule does not hold"}},
		{"gembo failing to change rules", gemboFails("rules change"), []string{SuiteRules}, []string{"enters once the changed rule holds"}},
		{"gembo failing to add rules", gemboFails("rules add"), []string{SuiteRules}, []string{"exits by the rule that holds"}},
		{"gembo failing to cancel rules", gemboFails("rules cancel"), []string{SuiteRules}, []string{"cancelling the entry"}},
		{"gembo failing to show rules", gemboFails("rules show"), []string{SuiteRules}, []string{"waits while the rule does not hold"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			tc.fault(w)
			rep := runIn(w, specOf(tc.suites...))
			expectFail(t, rep, tc.step...)
			if rep.Passed() {
				t.Errorf("a run with %s passed", tc.name)
			}
			if !w.allFlat() || !rep.Flat() {
				t.Errorf("an account is not flat after %s:\n%s", tc.name, summary(rep))
			}
			if w.mode != orderguard.ModeLive && tc.name != "a restart into dry_run that fails" {
				t.Errorf("the stack was left in %q", w.mode)
			}
		})
	}
}

// The armed suite arms one deal that waits and one that enters, in the direction
// the opportunity is listed, and leaves no deal armed.
func TestTheArmedSuiteEntersOneDealAndLeavesNoneArmed(t *testing.T) {
	w := newWorld()
	rep := runIn(w, named(specOf(SuiteArmed)))

	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	if len(w.armed) != 2 || len(w.positions) != 1 {
		t.Fatalf("%d deals armed and %d positions, want 2 and 1", len(w.armed), len(w.positions))
	}
	listed := w.opportunities()
	for id, req := range w.armed {
		if state := w.deals[id].Deal.State; state == domain.DealStateArmed {
			t.Errorf("deal %s is still armed", id)
		}
		if !slices.ContainsFunc(listed, func(a domain.Arbitrage) bool {
			long, short := a.Direction()
			return long == req.Long && short == req.Short
		}) {
			t.Errorf("armed long %s short %s, which is not as listed", req.Long, req.Short)
		}
		if req.MaxImpact.IsZero() || req.ExpiresIn != armedFor {
			t.Errorf("armed with max impact %s for %s", req.MaxImpact, req.ExpiresIn)
		}
	}
}

// A deal that the run leaves armed is cancelled by the cleanup, through the API,
// also when gembo cannot.
func TestTheCleanupCancelsADealLeftArmed(t *testing.T) {
	w := newWorld()
	w.f.armedNeverEnters, w.f.gemboFails = true, "deals cancel"
	rep := runIn(w, specOf(SuiteArmed))

	if rep.Passed() {
		t.Fatal("passed")
	}
	for id := range w.armed {
		if state := w.deals[id].Deal.State; state == domain.DealStateArmed {
			t.Errorf("deal %s is still armed after the run", id)
		}
	}
}

// Whatever a scenario leaves, no order is left waiting and no account holds
// anything: the next scenario starts from nothing, and so does the next run.
func TestTheRulesSuiteLeavesNoOrderWaiting(t *testing.T) {
	for name, f := range map[string]func(*world){
		"nothing broken":      func(*world) {},
		"never enters":        func(w *world) { w.f.rulesNeverEnter = true },
		"never exits":         func(w *world) { w.f.rulesNeverExit = true },
		"gembo cannot cancel": func(w *world) { w.f.rulesNeverExit, w.f.gemboFails = true, "rules cancel" },
		"cannot be armed":     func(w *world) { w.f.gemboExitsOne = "deals arm" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			f(w)
			rep := runIn(w, specOf(SuiteRules))
			for _, o := range w.work {
				if o.State != domain.WorkEnded {
					t.Errorf("order %s is still %s after the run:\n%s", o.ID, o.State, summary(rep))
				}
			}
			if !w.allFlat() || !rep.Flat() {
				t.Errorf("an account is not flat:\n%s", summary(rep))
			}
		})
	}
}

// A market whose orders are too big for two of them to fit under the leg cap
// cannot be stopped half way, and those scenarios say they were skipped.
func TestTheRulesSuiteSkipsWhatTheCapCannotHold(t *testing.T) {
	w := newWorld()
	w.capLeg = decimal.NewFromInt(15)
	rep := runIn(w, specOf(SuiteRules))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	skipped := 0
	for _, s := range steps(rep, "rules", "half way") {
		if s.Status != StatusSkip {
			t.Errorf("%s was run", label(s))
		}
		skipped++
	}
	if skipped != 3 {
		t.Errorf("%d half way scenarios skipped, want 3:\n%s", skipped, summary(rep))
	}
}

// The funding position of each pair is opened with a max impact and its report
// sets the predicted fill beside the real one; the spread position is opened
// without. The open over its limit is refused with nothing stored or sent.
func TestTheRunOpensWithAndWithoutAMaxImpact(t *testing.T) {
	w := newWorld()
	rep := runIn(w, specOf(SuiteOpenClose))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	for _, req := range w.creates {
		limited := req.Target.IsZero()
		if req.MaxImpact.IsZero() == limited {
			t.Errorf("a request with target %s has max impact %s", req.Target, req.MaxImpact)
		}
	}
	for _, s := range steps(rep, "funding P&L") {
		if !strings.Contains(s.Detail, "long quoted") || !strings.Contains(s.Detail, "short quoted") || !strings.Contains(s.Detail, "predicted") {
			t.Errorf("%s says %q, want the predicted and filled prices", label(s), s.Detail)
		}
	}
	if len(steps(rep, "funding P&L")) != len(DefaultSpec().AllPairs()) {
		t.Errorf("%d funding P&L steps, want one per pair", len(steps(rep, "funding P&L")))
	}

	w = newWorld()
	rep = runIn(w, specOf(SuiteNegative))
	if s := steps(rep, "an open over the max impact is refused"); len(s) != 1 || s[0].Status != StatusPass {
		t.Fatalf("got %+v:\n%s", s, summary(rep))
	}
	for _, req := range w.creates {
		if !req.MaxImpact.IsZero() {
			t.Errorf("a position was stored with max impact %s", req.MaxImpact)
		}
	}
	if !w.allFlat() || !rep.Flat() {
		t.Error("not flat")
	}
}

func TestTheNextPositionWaitsForTheBalancesToBeRecorded(t *testing.T) {
	w := newWorld()
	spec := specOf(SuiteOpenClose)
	spec.Timing.Snapshot = time.Second // too short for position-manager
	rep := runIn(w, spec)
	expectFail(t, rep, "account equity")
	if !w.allFlat() || !rep.Flat() {
		t.Errorf("an account is not flat:\n%s", summary(rep))
	}
}

// An account with one position of the run has no record of its balance from
// before it, so its equity cannot be compared. That is a skip, also for a suite
// named by flag, and never a pass.
func TestARunOfOnePositionSkipsTheAccountEquity(t *testing.T) {
	for _, suite := range []string{SuiteArmed, SuiteFunding, SuiteNegative} {
		t.Run(suite, func(t *testing.T) {
			w := newWorld()
			if suite == SuiteFunding {
				w.settleIn = 4 * time.Minute
			}
			rep := runIn(w, named(specOf(suite)))
			if !rep.Passed() {
				t.Fatalf("did not pass:\n%s", summary(rep))
			}
			got := steps(rep, "account equity")
			if len(got) != 2 {
				t.Fatalf("%d account equity steps, want one per leg:\n%s", len(got), summary(rep))
			}
			for _, s := range got {
				if s.Status != StatusSkip {
					t.Errorf("%s is %s: %s", label(s), s.Status, s.Detail)
				}
			}
		})
	}
}

// From two positions on an account its equity has to be compared: a balance
// that was not recorded fails the run.
func TestARunOfTwoPositionsMustCompareTheAccountEquity(t *testing.T) {
	spec := specOf(SuiteOpenClose)
	spec.Pairs = PairsOne

	rep := runIn(newWorld(), spec)
	if got := steps(rep, "account equity"); !rep.Passed() || len(got) != 2 ||
		got[0].Status != StatusPass || got[1].Status != StatusPass {
		t.Fatalf("got %+v:\n%s", got, summary(rep))
	}

	w := newWorld()
	w.f.noEquityRecords = true
	rep = runIn(w, spec)
	expectFail(t, rep, "account equity")
	if rep.Passed() {
		t.Error("passed")
	}
}

func gemboFails(command string) func(*world) {
	return func(w *world) { w.f.gemboFails = command }
}

// Every step that gembo has a command for runs it. The API is asked directly only
// for the open that gembo will not ask for, and by a cleanup with something to do.
func TestTheStepsRunGembo(t *testing.T) {
	w := newWorld()
	rep := runIn(w, specOf(SuiteOpenClose, SuiteAutoPaths, SuiteNegative))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	for _, command := range []string{
		"markets", "tickers", "funding-rates",
		"positions preflight", "positions open", "positions list", "positions show", "positions close", "positions wait",
		"pnl show", "pnl reconcile", "pnl equity", "guard", "halt", "resume",
	} {
		if !slices.Contains(w.commands, command) {
			t.Errorf("the run never ran gembo %s", command)
		}
	}
	if w.apiCreates != 1 {
		t.Errorf("%d opens went past gembo, want only the one under the kill switch", w.apiCreates)
	}
	if w.apiCloses != 0 {
		t.Errorf("%d closes went past gembo in a run that passed", w.apiCloses)
	}
	if s := steps(rep, "gembo will not open under the kill switch"); len(s) != 1 || s[0].Status != StatusPass {
		t.Errorf("got %+v", s)
	}
}

// An open that gembo reports as failed leaves the run no ID. The cleanup still
// finds the position and closes it, so that the records say closed as well.
func TestCleanupClosesAPositionWhoseOpenGemboReportedAsFailed(t *testing.T) {
	w := newWorld()
	w.f.gemboLosesOpenReply = true
	rep := runIn(w, specOf(SuiteOpenClose))
	expectFail(t, rep, "funding open")
	if !w.allFlat() || !rep.Flat() {
		t.Errorf("not flat:\n%s", summary(rep))
	}
	if w.apiCloses == 0 {
		t.Error("the cleanup asked for no close")
	}
	for id, p := range w.positions {
		if p.Status != domain.PositionStatusClosed && p.Status != domain.PositionStatusFailed {
			t.Errorf("position %s is still %s", id, p.Status)
		}
	}
}

// A close that gembo reports and does not make is closed by the cleanup, which
// does not ask gembo.
func TestCleanupDoesNotUseGembo(t *testing.T) {
	w := newWorld()
	w.f.gemboSaysClosed = true
	rep := runIn(w, specOf(SuiteOpenClose))
	expectFail(t, rep, "accounts flat")
	if !w.allFlat() || !rep.Flat() || w.apiCloses == 0 {
		t.Errorf("the cleanup did not close what gembo had not (%d closes):\n%s", w.apiCloses, summary(rep))
	}
}

func TestCleanupSetsTheKillSwitchBeforeItClosesAnything(t *testing.T) {
	w := newWorld()
	w.f.closeLeaves = "okx" // a leg the cleanup has to close at the venue
	rep := runIn(w, specOf(SuiteOpenClose))
	if !rep.Halted || !w.halted {
		t.Errorf("the cleanup did not set the kill switch:\n%s", summary(rep))
	}
	// The last halt is the cleanup's: it comes before the flatten at the venues,
	// and the closes through the API that follow it are not held back.
	lastHalt := slices.Index(w.events, "halt")
	for i, e := range w.events {
		if e == "halt" {
			lastHalt = i
		}
	}
	firstFlatten := slices.Index(w.events, "flatten")
	if lastHalt < 0 || firstFlatten < 0 || lastHalt > firstFlatten {
		t.Errorf("events %v: want the kill switch set before the accounts are flattened", w.events)
	}
	if !strings.Contains(summary(rep), "cleanup set the kill switch") {
		t.Error("the summary does not say that the kill switch was set")
	}
}

func TestACleanupThatCannotSetTheKillSwitchStillFlattens(t *testing.T) {
	w := newWorld()
	w.f.closeLeaves = "okx"
	env := w.env()
	env.API = noHalt{w}
	rep := Run(context.Background(), env, specOf(SuiteOpenClose))
	if rep.Halted {
		t.Error("the report says the kill switch was set")
	}
	if !w.allFlat() || !rep.Flat() {
		t.Errorf("not flat:\n%s", summary(rep))
	}
}

// noHalt is the world with an API that cannot set the kill switch.
type noHalt struct{ *world }

func (noHalt) Halt(context.Context, string) error { return errors.New("the API is down") }

func TestCloseIsLetThroughUnderTheKillSwitch(t *testing.T) {
	w := newWorld()
	rep := runIn(w, specOf(SuiteNegative))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	if s := steps(rep, "close under the kill switch"); len(s) != 1 || s[0].Status != StatusPass {
		t.Errorf("got %+v", s)
	}
}

func TestDryRunIsRestoredWhenItsStepFails(t *testing.T) {
	w := newWorld()
	w.f.guardAllowsAll = true // the open in dry_run is not refused
	rep := runIn(w, specOf(SuiteNegative))
	expectFail(t, rep, "in dry_run is refused")
	if w.mode != orderguard.ModeLive {
		t.Errorf("mode %q after the run", w.mode)
	}
	if s := steps(rep, "live again"); len(s) != 1 || s[0].Status != StatusPass {
		t.Errorf("got %+v", s)
	}
}

func TestAnAccountThatCannotBeFlattenedIsNotFlat(t *testing.T) {
	w := newWorld()
	w.f.flattenLeaves = "okx"
	w.f.closeLeaves = "okx"
	rep := runIn(w, specOf(SuiteOpenClose))
	if rep.Flat() || rep.Passed() {
		t.Errorf("a leg that stayed open was reported flat:\n%s", summary(rep))
	}
	if !strings.Contains(summary(rep), "NOT FLAT") {
		t.Errorf("the summary does not say so:\n%s", summary(rep))
	}
}

func TestDeadlineEndsTheRunAndStillCleansUp(t *testing.T) {
	w := newWorld()
	spec := specOf(SuiteOpenClose)
	spec.Deadline = time.Nanosecond
	rep := runIn(w, spec)
	if rep.Passed() || rep.Aborted == "" {
		t.Errorf("a run past its deadline passed:\n%s", summary(rep))
	}
	if !rep.CleanupRan || !w.allFlat() {
		t.Errorf("no cleanup after the deadline:\n%s", summary(rep))
	}
}

func TestAnInterruptEndsTheRunAndStillCleansUp(t *testing.T) {
	w := newWorld()
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel as soon as a position is open: the cleanup must still close it.
	env := w.env()
	clock := &cancelOnOpen{world: w, cancel: cancel}
	env.Clock, w.clock = clock, clock
	rep := Run(ctx, env, specOf(SuiteOpenClose))
	if rep.Passed() {
		t.Errorf("an interrupted run passed:\n%s", summary(rep))
	}
	if !w.allFlat() || !rep.Flat() {
		t.Errorf("an interrupt left a position open:\n%s", summary(rep))
	}
}

// cancelOnOpen is the world's clock, which cancels the run once a position is
// open.
type cancelOnOpen struct {
	*world
	cancel func()
}

func (c *cancelOnOpen) Sleep(ctx context.Context, d time.Duration) error {
	err := c.world.Sleep(ctx, d)
	for _, p := range c.positions {
		if p.Status == domain.PositionStatusOpen {
			c.cancel()
		}
	}
	return err
}

func TestInvalidSpecIsAborted(t *testing.T) {
	w := newWorld()
	spec := specOf()
	rep := runIn(w, spec)
	if rep.Aborted == "" || rep.Passed() || len(w.creates) != 0 {
		t.Errorf("got %+v", rep)
	}
}
