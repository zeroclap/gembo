package e2epublic

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// Issue #27 puts every venue behind the same standard as Bybit: integration
// tests, a recording of their raw responses, and a replay e2e with doctored
// fixtures that must fail. The integration tests can only be written from
// anywhere; the recording can only be made where the venue's REST and
// WebSocket endpoints are reachable directly (Binance also needs non-US
// egress). So a venue can have its tests before it has its recording.
//
// That gap is allowed to exist only in the open. A venue with integration tests
// and no recording must be listed below with the reason, and the entry must go
// the moment the recording is committed. Without this, a venue could sit at
// "tests written" indefinitely and nothing in CI would say so.

// recordingPending maps a venue with integration tests but no recording yet to
// why. Remove the entry in the PR that commits the recording.
var recordingPending = map[string]string{
	"htx": "HTX could not be reached when its adapter was written (issue #244). Record it with " +
		"`make test-integration INTEGRATION_EXCHANGES=htx` from a host that reaches api.hbdm.vn",
}

// twoStreamVenues deliver prices and the top of book as separate streams, so
// their recording also holds bids_asks.json (see internal/exchanges/replay).
var twoStreamVenues = map[string]bool{"aster": true, "binance": true, "gate": true, "htx": true, "kucoin": true}

func requiredFixtureFiles(venue string) []string {
	files := []string{"markets.json", "tickers.json", "funding_rates.json", "order_book.json"}
	if twoStreamVenues[venue] {
		files = append(files, "bids_asks.json")
	}
	if ccxtutil.HasFundingHistory(venue) {
		files = append(files, "funding_history.json")
	}
	return files
}

// venuesWithIntegrationTests lists the exchange directories that hold an
// integration test file.
func venuesWithIntegrationTests(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../exchanges/*/integration_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var venues []string
	for _, f := range files {
		venues = append(venues, filepath.Base(filepath.Dir(f)))
	}
	sort.Strings(venues)
	return venues
}

// missingFixtureFiles are the required files of venue's recording that do not
// exist. All of them missing means no recording; some means a broken one.
func missingFixtureFiles(venue string) (missing []string, total int) {
	for _, name := range requiredFixtureFiles(venue) {
		total++
		if _, err := os.Stat(filepath.Join("..", "exchanges", venue, "testdata", "fixtures", name)); err != nil {
			missing = append(missing, name)
		}
	}
	return missing, total
}

func TestEveryVenueWithIntegrationTestsHasARecordingOrIsPending(t *testing.T) {
	venues := venuesWithIntegrationTests(t)
	if len(venues) == 0 {
		t.Fatal("found no integration tests under ../exchanges/*/")
	}

	seen := map[string]bool{}
	for _, v := range venues {
		seen[v] = true
		missing, total := missingFixtureFiles(v)
		reason, pending := recordingPending[v]

		switch {
		case len(missing) == 0 && pending:
			t.Errorf("%s has a complete recording, so it is no longer pending: remove it from recordingPending (was: %s)", v, reason)
		case len(missing) == total && !pending:
			t.Errorf("%s has integration tests but no recording: record it, or list it in recordingPending with the reason", v)
		case len(missing) > 0 && len(missing) < total:
			t.Errorf("%s has a partial recording, missing %s: re-record it from a run where every integration test passes", v, strings.Join(missing, ", "))
		}
	}
	for v := range recordingPending {
		if !seen[v] {
			t.Errorf("recordingPending lists %s, which has no integration tests: remove the entry", v)
		}
	}
	for v, reason := range recordingPending {
		t.Logf("pending recording: %s: %s", v, reason)
	}
}

// A typo in twoStreamVenues would make the guard demand the wrong files, or
// none, for a venue; every entry must be a real exchange directory.
func TestTwoStreamVenuesAreKnownToTheRecordingGuard(t *testing.T) {
	for v := range twoStreamVenues {
		if _, err := os.Stat(filepath.Join("..", "exchanges", v)); err != nil {
			t.Errorf("twoStreamVenues lists %s, which is not an exchange directory: %v", v, err)
		}
	}
}
