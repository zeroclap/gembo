package gembocli

// A list of opportunities holds a row for every pair of venues of every symbol,
// and grew past what one reply may hold (issue #203). A command that wants one
// pair asks for its symbol, and reads a few rows whatever the markets grow to.
// A command that needs every row may read up to maxListBytes, and no other reply
// may be that large.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// listRoutes is a strategy's route, and a row of it for a symbol.
var listRoutes = map[string]struct {
	route string
	row   func(symbol string) Arbitrage
}{
	kindFunding: {"GET /v1/arbitrage/funding", func(s string) Arbitrage {
		return fundingOpp(s, "bybit", "okx", "1", "0.5", false, time.Second)
	}},
	kindSpread: {"GET /v1/arbitrage/spread", func(s string) Arbitrage {
		return spreadOpp(s, "bybit", "okx", "0.3", "0.2", "0.1", time.Second)
	}},
}

// bigList is the rows of BTC first, as the API ranks them, and then of as many
// other symbols as it takes for the reply to hold more than size bytes.
func bigList(t *testing.T, kind string, size int) []Arbitrage {
	t.Helper()
	row := listRoutes[kind].row
	rows := []Arbitrage{row("BTC/USDT:USDT")}
	filler, err := json.Marshal(row("C00000/USDT:USDT"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= size/len(filler); i++ {
		rows = append(rows, row(fmt.Sprintf("C%05d/USDT:USDT", i)))
	}
	if raw, err := json.Marshal(rows); err != nil || len(raw) <= size {
		t.Fatalf("the list is %d bytes (%v), want more than %d", len(raw), err, size)
	}
	return rows
}

// rowsOf are the rows a request is answered with, as the API answers it: every
// row, or the rows of the symbol it names, spelled as they are. named is that it
// names one.
func rowsOf(rows []Arbitrage, r *http.Request) (kept []Arbitrage, named bool) {
	symbol, named := r.URL.Query()["symbol"]
	if !named {
		return rows, false
	}
	kept = []Arbitrage{}
	for _, row := range rows {
		if len(symbol) == 1 && row.Symbol == symbol[0] {
			kept = append(kept, row)
		}
	}
	return kept, true
}

// serveRows answers a list route with rows, all of them or those of a symbol. A
// whole list that no command may read, as when the markets have grown, is what
// onlyBySymbol answers instead.
func serveRows(f *fakeAPI, route string, rows []Arbitrage, onlyBySymbol bool) {
	f.on(route, func(w http.ResponseWriter, r *http.Request) {
		kept, named := rowsOf(rows, r)
		if onlyBySymbol && !named {
			writeOver(w, maxListBytes)
			return
		}
		reply(w, http.StatusOK, kept)
	})
}

// writeOver answers with more than n bytes, which is as far as a command reads.
func writeOver(w http.ResponseWriter, n int) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"data":[`)
	chunk := strings.Repeat("0,", 1<<15)
	for written := 0; written <= n; written += len(chunk) {
		if _, err := io.WriteString(w, chunk); err != nil {
			return // the command stopped reading
		}
	}
}

// A lookup of one pair names its symbol, so that the whole list is not what it
// reads: here the whole list is more than any command may read.
func TestOnePairIsReadBySymbolWhateverTheListHolds(t *testing.T) {
	const symbol = "BTC/USDT:USDT"
	funding := bigList(t, kindFunding, 1<<10)
	spread := bigList(t, kindSpread, 1<<10)
	for name, tc := range map[string]struct {
		api   func(t *testing.T) *fakeAPI
		args  []string
		stdin string
		kind  string
		want  []string
	}{
		"simulate funding": {simulateAPI, simulateFundingArgs, "", kindFunding, []string{"A what-if: nothing was sent or created."}},
		"simulate spread":  {simulateAPI, simulateSpreadArgs, "", kindSpread, []string{"A what-if: nothing was sent or created."}},
		"open with a minimum APR": {edgeAPI, with("-min-net-apr", "0.1"), "y\n", kindFunding,
			[]string{"edge      net APR after fees 0.5%", "Created position"}},
		"open with a minimum spread": {edgeAPI, with("-target-spread", "0.05", "-min-net-spread", "0.05"), "y\n", kindSpread,
			[]string{"edge      net spread 0.1%", "Created position"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.api(t)
			serveRows(f, listRoutes[kindFunding].route, funding, true)
			serveRows(f, listRoutes[kindSpread].route, spread, true)
			r := f.run(tc.stdin, tc.args...)
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, tc.want...)

			reads := f.askedFor("GET", "/v1/arbitrage/"+tc.kind)
			if len(reads) == 0 {
				t.Fatalf("no %s opportunity was read", tc.kind)
			}
			for _, c := range reads {
				if want := "/v1/arbitrage/" + tc.kind + "?symbol=" + url.QueryEscape(symbol); c.Path != want {
					t.Errorf("read %s, want %s", c.Path, want)
				}
			}
		})
	}
}

// What a command that needs every row reads is more than a reply may ordinarily
// hold: the list of every pair of venues of every symbol.
func TestAListOfOpportunitiesMayBeLargerThanOtherReplies(t *testing.T) {
	for _, kind := range []string{kindFunding, kindSpread} {
		t.Run(kind, func(t *testing.T) {
			f := edgeAPI(t)
			serveRows(f, listRoutes[kind].route, bigList(t, kind, maxResponseBytes+1<<20), false)

			r := f.run("", "opportunities", kind, "-short", "-limit", "3")
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, "BTC/USDT:USDT", "showing 3 of ")
			if reads := f.askedFor("GET", "/v1/arbitrage/"+kind); len(reads) != 1 || reads[0].Path != "/v1/arbitrage/"+kind {
				t.Errorf("reads = %+v, want one of the whole list", reads)
			}

			// A REF is a hash of the key, so that finding its row reads them all.
			ref, args := btcFundingRef, refOpen(btcFundingRef)
			if kind == kindSpread {
				ref, args = btcSpreadRef, refOpen(btcSpreadRef, "-target-spread", "0.05")
			}
			r = f.run("y\n", args...)
			wantCode(t, r, 0)
			if len(createCalls(f)) != 1 {
				t.Fatalf("REF %s: create calls = %d, want 1\n%s", ref, len(createCalls(f)), r.stderr)
			}
		})
	}
}

// The list has a bound too, and it is the only reply that may be this large.
func TestOnlyAListOfOpportunitiesHasTheLargerBound(t *testing.T) {
	f := opportunitiesAPI(t)
	f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) { writeOver(w, maxListBytes) })
	f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) { writeOver(w, maxResponseBytes) })

	r := f.run("", "opportunities", "funding")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, fmt.Sprintf("GET /v1/arbitrage/funding reply: more than %d bytes", maxListBytes))

	r = f.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, fmt.Sprintf("GET /v1/positions reply: more than %d bytes", maxResponseBytes))
}
