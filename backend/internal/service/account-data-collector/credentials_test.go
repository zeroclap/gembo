package accountdatacollector

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A new installation has no credential, and the collector must stay up until it
// is stopped: a service that exits for that is restarted forever, and a deploy
// reports it as a failure (issue #76). Picking up the first credential that is
// saved later is TestCollectorFollowsTheStoredCredentials.
func TestStaysUpWithNoCredentialAndStopsWhenAsked(t *testing.T) {
	list := &credentialList{}
	cancel, done := runCollector(t, list, &accounts{}, &logBuffer{})

	list.settle(t) // it has looked for a credential more than once and is still up
	select {
	case err := <-done:
		t.Fatalf("the collector stopped with no credential stored: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want the cancellation", err)
		}
	case <-time.After(waitMax):
		t.Fatal("Run did not return after cancel")
	}
}

// A collector that cannot read the credentials at its start does not run on
// nothing: the deploy sees it fail.
func TestFailsWhenTheCredentialsCannotBeReadAtStart(t *testing.T) {
	broken := errors.New("database is gone")
	list := &credentialList{}
	list.set(broken)
	_, done := runCollector(t, list, &accounts{}, &logBuffer{})

	select {
	case err := <-done:
		if !errors.Is(err, broken) {
			t.Errorf("Run = %v, want it to wrap %v", err, broken)
		}
	case <-time.After(waitMax):
		t.Fatal("Run did not return")
	}
}
