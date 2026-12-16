package e2eprivate

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Status is how a step ended.
type Status string

const (
	StatusPass Status = "pass"
	StatusFail Status = "fail"
	// StatusSkip is a step that was not run and is said not to have passed. A
	// suite named by flag is never skipped: it fails instead. A check that the
	// run's own orders cannot make possible (stepAccounts) is a skip either way.
	StatusSkip Status = "skip"
)

// Step is one check and how it ended. Detail says why a step failed or was
// skipped. It never holds a key, an account ID or a balance.
type Step struct {
	Suite  string
	Pair   string // "bybit/okx", or "" when the step is not about a pair
	Name   string
	Status Status
	Detail string
	Took   time.Duration
}

// Leftover is what was found on an account at the end, before or after cleanup.
type Leftover struct {
	Venue string
	Found int
	Flat  bool
}

// Report is what a run found.
type Report struct {
	Commit  string
	Started time.Time
	Elapsed time.Duration
	// Spec is what was asked for, in words.
	Suites []string
	Steps  []Step
	// Selected names the market chosen for each pair. A symbol is public data.
	Selected map[string]string
	// Cleanup is how each account ended: the run is not clean unless every one
	// is flat.
	Cleanup []Leftover
	// CleanupRan is that the cleanup ran at all.
	CleanupRan bool
	// Halted is that the cleanup set the kill switch of the stack under test,
	// which goes away with the run. It stops the automatic paths from opening
	// exposure while the accounts are flattened.
	Halted bool
	// Aborted is why the run stopped before its steps were done, if it did:
	// a failed start check, a stack that did not start, a selection that found
	// nothing, the deadline.
	Aborted string
	LogTail string
}

// Failed returns the steps that failed.
func (r Report) Failed() []Step {
	var out []Step
	for _, s := range r.Steps {
		if s.Status == StatusFail {
			out = append(out, s)
		}
	}
	return out
}

// Flat reports whether every account ended flat. A run that did not clean up is
// not flat.
func (r Report) Flat() bool {
	if !r.CleanupRan {
		return false
	}
	for _, l := range r.Cleanup {
		if !l.Flat {
			return false
		}
	}
	return true
}

// Passed reports whether the run can be trusted: it ran steps, none failed, it
// was not stopped early, and every account ended flat.
func (r Report) Passed() bool {
	if r.Aborted != "" || !r.Flat() || len(r.Failed()) > 0 {
		return false
	}
	for _, s := range r.Steps {
		if s.Status == StatusPass {
			return true
		}
	}
	return false
}

// WriteSummary prints what the run found: one line per step, then how each
// account ended, then the verdict.
func (r Report) WriteSummary(w io.Writer) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	p("e2e-private %s", r.Commit)
	if len(r.Suites) > 0 {
		p("suites: %s", strings.Join(r.Suites, ", "))
	}
	pairs := make([]string, 0, len(r.Selected))
	for pair := range r.Selected {
		pairs = append(pairs, pair)
	}
	sort.Strings(pairs)
	for _, pair := range pairs {
		p("selected %s: %s", pair, r.Selected[pair])
	}
	for _, s := range r.Steps {
		line := fmt.Sprintf("%-4s %s", s.Status, label(s))
		if s.Took > 0 {
			line += fmt.Sprintf(" (%s)", s.Took.Round(100*time.Millisecond))
		}
		if s.Detail != "" {
			line += ": " + s.Detail
		}
		p("%s", line)
	}
	if r.Aborted != "" {
		p("ABORTED: %s", r.Aborted)
	}
	if r.Halted {
		p("cleanup set the kill switch")
	}
	for _, l := range r.Cleanup {
		verdict := "ok"
		if !l.Flat {
			verdict = "FAIL"
		}
		p("cleanup %s flat %s (found %d)", l.Venue, verdict, l.Found)
	}
	if !r.CleanupRan {
		p("cleanup did not run")
	}
	if !r.Flat() {
		p("NOT FLAT: an account may still hold a position. Run private-flatten.")
	}
	if r.Elapsed > 0 {
		p("elapsed %s", r.Elapsed.Round(time.Second))
	}
	if r.Passed() {
		p("PASS")
	} else {
		p("FAIL")
	}
	if r.LogTail != "" && !r.Passed() {
		p("\n%s", r.LogTail)
	}
}

func label(s Step) string {
	parts := []string{s.Suite}
	if s.Pair != "" {
		parts = append(parts, s.Pair)
	}
	parts = append(parts, s.Name)
	return strings.Join(parts, " / ")
}
