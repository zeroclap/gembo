package e2eprivate

import (
	"slices"
	"strings"
	"testing"
)

// The top-up suite against the fake world (issue #377).

func TestTopUpSuitePasses(t *testing.T) {
	w := newWorld()
	rep := runIn(w, named(specOf(SuiteTopUp)))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	// Each venue was tested: a leg on each was topped up.
	on := steps(rep, "top up switched on")
	for _, venue := range worldVenues[:len(DefaultSpec().Venues)] {
		if !slices.ContainsFunc(on, func(s Step) bool { return strings.Contains(s.Detail, venue) }) {
			t.Errorf("%s was not topped up: %+v", venue, on)
		}
	}
	if !w.allFlat() {
		t.Error("not flat")
	}
	// Each leg that is still under the trigger is given a second one, within the
	// day's cap.
	for id, transfers := range w.transfers {
		if len(transfers) < 2 {
			t.Errorf("%s: %d transfers", id, len(transfers))
		}
	}
}

func TestTopUpSuiteFailsWhatIsBroken(t *testing.T) {
	for name, c := range map[string]struct {
		break_ func(*faults)
		step   string
		says   string
	}{
		"nothing is sent":        {func(f *faults) { f.topUpNever = true }, "top up switched on", "not every leg"},
		"the venue has nothing":  {func(f *faults) { f.topUpNotAtVenue = true }, "top up switched on", "shows no margin added"},
		"over the cap":           {func(f *faults) { f.topUpOverCap = true }, "top up switched on", "over the cap of"},
		"over the leg's day":     {func(f *faults) { f.topUpOverLegDay = true }, "top up switched on", "a leg a day"},
		"no refusal without now": {func(f *faults) { f.topUpNeverAsks = true }, "top up switched on", "without -now"},
		"not in the deal":        {func(f *faults) { f.topUpNotTold = true }, "top up switched on", "does not tell"},
		"sent after off":         {func(f *faults) { f.topUpIgnoresOff = true }, "top up switched off", "more transfers"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			c.break_(&w.f)
			rep := runIn(w, named(specOf(SuiteTopUp)))
			s := expectFail(t, rep, c.step)
			if !strings.Contains(s.Detail, c.says) {
				t.Errorf("detail %q does not say %q", s.Detail, c.says)
			}
			if !w.allFlat() {
				t.Error("not flat")
			}
		})
	}
}

// The suite moves margin of its own, so a run takes it only when it is named.
func TestTopUpSuiteIsRunOnlyWhenNamed(t *testing.T) {
	all, err := ParseSuites("all")
	if err != nil || slices.Contains(all, SuiteTopUp) || slices.Contains(DefaultSpec().Suites, SuiteTopUp) {
		t.Errorf("all = %v, %v", all, err)
	}
	named, err := ParseSuites("funding,topup")
	if err != nil || !slices.Equal(named, []string{SuiteTopUp, SuiteFunding}) {
		t.Errorf("named = %v, %v", named, err)
	}
}

// With the path off nothing is sent at all, and the run says why.
func TestTopUpSuiteNeedsThePathOn(t *testing.T) {
	w := newWorld()
	w.f.topUpSwitchedOff = true
	rep := runIn(w, named(specOf(SuiteTopUp)))
	if rep.Passed() {
		t.Fatal("passed")
	}
	if len(w.creates) != 0 {
		t.Errorf("%d positions were asked for", len(w.creates))
	}
}
