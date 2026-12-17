package e2epublic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// A process that dies ends the gathering at once, and says which and why.
func TestGatherOpportunitiesStopsWhenAProcessExits(t *testing.T) {
	api := NewAPIClient("http://127.0.0.1:1", "")
	spec := fleetSpec([]string{"bybit", "okx"})
	spec.Window = time.Minute
	died := errors.New("arbitrage-worker exited: exit status 3")

	start := time.Now()
	d := GatherOpportunities(context.Background(), spec, api, func() error { return died })

	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s: a dead process must end the wait", time.Since(start))
	}
	if len(d.Extra) != 1 || d.Extra[0].Kind != KindProcessExited || d.Polls != 0 || len(d.Rows) != 0 {
		t.Fatalf("data = %+v, want the exit and nothing read", d)
	}
}

// A list that cannot be read is an API error and is not read as "no pair was
// served": the run says why it saw nothing.
func TestGatherOpportunitiesReportsAListThatFails(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Error(w, `{"error":{"code":"internal","message":"redis is down"}}`, http.StatusInternalServerError)
	}))
	defer srv.Close()
	spec := fleetSpec([]string{"bybit", "okx"})
	spec.Window = 300 * time.Millisecond

	d := GatherOpportunities(context.Background(), spec, NewAPIClient(srv.URL, ""), nil)
	rep := EvaluateOpportunities(spec, d)

	if d.ListErr == "" || asked.Load() == 0 {
		t.Fatalf("list error = %q after %d requests", d.ListErr, asked.Load())
	}
	if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindAPIError}) {
		t.Fatalf("kinds = %v, want only the failed request: %v", got, rep.Violations)
	}
}

// What the API says after the run was cancelled is not a finding: the run
// returns an error for it, as a venue's run does.
func TestGatherOpportunitiesKeepsQuietWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	spec := fleetSpec([]string{"bybit", "okx"})

	d := GatherOpportunities(ctx, spec, NewAPIClient("http://127.0.0.1:1", ""), nil)

	if len(d.Extra) != 0 || len(d.Faults) != 0 {
		t.Fatalf("data = %+v, want nothing for a run that was cancelled", d)
	}
}
