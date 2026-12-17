package e2epublic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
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

// How far behind the collector a row was is read at every poll, from the older of
// its two quotes, and a quote that is newer than the row had is counted as a
// change: how often the quotes moved is what says the lag was measured on quotes
// that did.
func TestGatherOpportunitiesReadsTheLagOfTheOlderQuoteAtEveryPoll(t *testing.T) {
	start := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The buy venue's quote is renewed every 100 ms, the sell venue's never.
		op := goodSpread(btc, "bybit", "okx")
		renewed := time.Since(start).Truncate(100 * time.Millisecond)
		op.Spread.BuyQuote = domain.QuoteTimes{ReceivedAt: start.Add(renewed)}
		op.Spread.SellQuote = domain.QuoteTimes{ReceivedAt: start}
		body, _ := json.Marshal(map[string]any{"data": []domain.Arbitrage{op}})
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	spec := fleetSpec([]string{"bybit", "okx"})
	spec.Symbols = []string{btc}
	spec.Window, spec.PollInterval = 700*time.Millisecond, 50*time.Millisecond

	d := GatherOpportunities(context.Background(), spec, NewAPIClient(srv.URL, ""), nil)

	// Both lists of BTC are served this row: a reading for each.
	if len(d.QuoteLags) < d.Polls {
		t.Fatalf("%d readings in %d polls, want one for every row read", len(d.QuoteLags), d.Polls)
	}
	var longest time.Duration
	for _, l := range d.QuoteLags {
		if l < 0 || l > 5*time.Second {
			t.Errorf("a reading of %s", l)
		}
		longest = max(longest, l)
	}
	// The older quote is the sell venue's, which is as old as the run is.
	if longest < 400*time.Millisecond {
		t.Errorf("the longest reading is %s, but a quote that never renewed is at least 400 ms old by the end", longest)
	}
	// The buy venue's was renewed about seven times in the window; the sell
	// venue's never, and the second sighting of a quote adds nothing.
	if d.QuoteChanges < 3 || d.QuoteChanges > 8 {
		t.Errorf("counted %d changes of a quote, want about 7 (the buy venue's)", d.QuoteChanges)
	}
}
