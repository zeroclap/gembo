package positionmanager

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

var (
	untracedMu sync.Mutex
	untraced   []string
)

// noteUntraced remembers a change of a position's status that was written with
// no event of its deal (issue #210).
func noteUntraced(what string) {
	untracedMu.Lock()
	defer untracedMu.Unlock()
	untraced = append(untraced, what)
}

// A lookup of an order whose call failed waits seconds between its tries (issue
// #67); the tests do not.
func TestMain(m *testing.M) {
	lookupDelays = []time.Duration{0, 0, 0}
	code := m.Run()
	// Every change of status, in every test of this package, names the event
	// that explains it.
	if code == 0 && len(untraced) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d changes of status were written with no deal event: %v\n", len(untraced), untraced)
		code = 1
	}
	os.Exit(code)
}
