package positionmanager

import (
	"os"
	"testing"
	"time"
)

// A lookup of an order whose call failed waits seconds between its tries (issue
// #67); the tests do not.
func TestMain(m *testing.M) {
	lookupDelays = []time.Duration{0, 0, 0}
	os.Exit(m.Run())
}
