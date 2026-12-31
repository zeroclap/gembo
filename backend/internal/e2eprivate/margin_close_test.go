package e2eprivate

import (
	"slices"
	"strings"
	"testing"
)

// The margin_close suite against the fake world (issue #379).

func TestMarginCloseSuitePasses(t *testing.T) {
	w := newWorld()
	rep := runIn(w, named(specOf(SuiteMarginClose)))
	if !rep.Passed() {
		t.Fatalf("did not pass:\n%s", summary(rep))
	}
	if len(steps(rep, "margin close closes both legs")) == 0 {
		t.Fatalf("nothing was closed in time:\n%s", summary(rep))
	}
	if !w.allFlat() {
		t.Error("not flat")
	}
}

func TestMarginCloseSuiteFailsWhatIsBroken(t *testing.T) {
	for name, c := range map[string]struct {
		break_ func(*faults)
		says   string
	}{
		"nothing is closed":      {func(f *faults) { f.closeNever = true }, "was not closed"},
		"another reason":         {func(f *faults) { f.closeWrongReason = true }, "closed with reason"},
		"not in the deal":        {func(f *faults) { f.closeNoTrigger = true }, "does not say"},
		"no refusal without now": {func(f *faults) { f.closeNeverAsks = true }, "without -now"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			c.break_(&w.f)
			rep := runIn(w, named(specOf(SuiteMarginClose)))
			s := expectFail(t, rep, "margin close closes both legs")
			if !strings.Contains(s.Detail, c.says) {
				t.Errorf("detail %q does not say %q", s.Detail, c.says)
			}
			if !w.allFlat() {
				t.Error("not flat")
			}
		})
	}
}

// It closes by a path of its own, so a run takes it only when it is named.
func TestMarginCloseSuiteIsRunOnlyWhenNamed(t *testing.T) {
	all, err := ParseSuites("all")
	if err != nil || slices.Contains(all, SuiteMarginClose) || slices.Contains(DefaultSpec().Suites, SuiteMarginClose) {
		t.Errorf("all = %v, %v", all, err)
	}
	named, err := ParseSuites("funding,margin_close")
	if err != nil || !slices.Equal(named, []string{SuiteMarginClose, SuiteFunding}) {
		t.Errorf("named = %v, %v", named, err)
	}
}

// With the path off nothing is opened, and the run says why.
func TestMarginCloseSuiteNeedsThePathOn(t *testing.T) {
	w := newWorld()
	w.f.closeSwitchedOff = true
	rep := runIn(w, named(specOf(SuiteMarginClose)))
	if rep.Passed() {
		t.Fatal("passed")
	}
	if len(w.creates) != 0 {
		t.Errorf("%d positions were asked for", len(w.creates))
	}
}
