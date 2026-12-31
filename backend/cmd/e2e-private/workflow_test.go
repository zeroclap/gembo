package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/e2eprivate"
)

// The private CI workflow refuses a suite it does not list, before the command
// is run, so every suite of the command has to be listed there.
func TestThePrivateCIWorkflowTakesEverySuite(t *testing.T) {
	raw, err := os.ReadFile("../../../.github/workflows/ci-private.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*suite='\(([a-z_|]+)\)'$`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("the workflow's list of suites was not found")
	}
	listed, want := strings.Split(m[1], "|"), slices.Clone(e2eprivate.AllSuites)
	slices.Sort(listed)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("the workflow takes %v, the command has %v", listed, want)
	}
	// The input's description and the refusal say which names there are.
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, "all, or some of ") {
			continue
		}
		for _, suite := range e2eprivate.AllSuites {
			if !strings.Contains(line, suite) {
				t.Errorf("%q does not name %s", strings.TrimSpace(line), suite)
			}
		}
	}
}
