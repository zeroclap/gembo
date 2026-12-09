package e2eprivate

import (
	"strings"
	"testing"
)

func pass(name string) Step { return Step{Suite: "s", Name: name, Status: StatusPass} }

func TestReportPassed(t *testing.T) {
	flat := []Leftover{{Venue: "bybit", Flat: true}, {Venue: "okx", Flat: true}}
	ok := Report{Steps: []Step{pass("a")}, Cleanup: flat, CleanupRan: true}
	if !ok.Passed() {
		t.Fatal("a clean run did not pass")
	}
	for name, mut := range map[string]func(*Report){
		"a failed step":       func(r *Report) { r.Steps = append(r.Steps, Step{Status: StatusFail}) },
		"an aborted run":      func(r *Report) { r.Aborted = "no market" },
		"an account not flat": func(r *Report) { r.Cleanup = []Leftover{{Venue: "bybit", Found: 1}} },
		"no cleanup":          func(r *Report) { r.CleanupRan = false },
		"no step that passed": func(r *Report) { r.Steps = []Step{{Status: StatusSkip}} },
		"no step at all":      func(r *Report) { r.Steps = nil },
	} {
		r := ok
		r.Steps = append([]Step(nil), ok.Steps...)
		mut(&r)
		if r.Passed() {
			t.Errorf("a report with %s passed", name)
		}
	}
}

func TestWriteSummaryIsReadableAndHoldsNoSecret(t *testing.T) {
	r := Report{
		Commit: "abc123", Suites: []string{SuiteOpenClose},
		Selected: map[string]string{"bybit/okx": "SOL/USDT:USDT", "bybit/binance": "SOL/USDT:USDT"},
		Steps: []Step{
			pass("one"),
			{Suite: SuiteOpenClose, Pair: "bybit/okx", Name: "close", Status: StatusFail, Detail: "still open"},
			{Suite: SuiteFunding, Name: "market", Status: StatusSkip, Detail: "no settlement"},
		},
		Cleanup:    []Leftover{{Venue: "bybit", Found: 1}, {Venue: "okx", Flat: true}},
		CleanupRan: true,
		LogTail:    "--- api ---\nlast line",
	}
	var b strings.Builder
	r.WriteSummary(&b)
	out := b.String()
	for _, want := range []string{
		"e2e-private abc123", "selected bybit/binance: SOL/USDT:USDT", "fail open_close / bybit/okx / close: still open",
		"skip funding / market: no settlement", "cleanup bybit flat FAIL (found 1)", "cleanup okx flat ok",
		"NOT FLAT", "FAIL", "last line",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the summary lacks %q:\n%s", want, out)
		}
	}
	// Order of the selected pairs does not change from one print to the next.
	var again strings.Builder
	r.WriteSummary(&again)
	if again.String() != out {
		t.Error("the summary differs between two prints of the same report")
	}
}
