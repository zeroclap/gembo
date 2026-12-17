package gembocli

// A list of opportunities holds a row for every pair of venues of every symbol,
// and grew past what one reply may hold (issues #203 and #231). A command that
// wants one pair asks for its symbol, and reads a few rows whatever the markets
// grow to. A command that needs every row reads them a page at a time, so that
// no reply is larger than any other and a list of any size can be read.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// oldListBytes is what a list of opportunities could hold before it was read by
// pages: the bound that issue #203 gave it, 8 times that of any other reply.
const oldListBytes = 64 << 20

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

// servedRow is a row of a list as the API writes it, and the symbol it is of.
type servedRow struct {
	symbol string
	raw    json.RawMessage
}

// served writes rows as the API does.
func served(t *testing.T, rows ...Arbitrage) []servedRow {
	t.Helper()
	out := make([]servedRow, len(rows))
	for i, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = servedRow{symbol: row.Symbol, raw: raw}
	}
	return out
}

// padded is a row with n bytes of something the CLI does not read, to make a
// list larger without making it long.
func padded(row servedRow, n int) servedRow {
	raw := append(bytes.Clone(row.raw[:len(row.raw)-1]), `,"pad":"`...)
	raw = append(raw, bytes.Repeat([]byte("x"), n)...)
	return servedRow{symbol: row.symbol, raw: append(raw, `"}`...)}
}

// topSymbol is the symbol of the best-ranked row of bigList. It is last in the
// order of the pairs, so that only a list that is ranked puts it first.
const topSymbol = "ZZZ/USDT:USDT"

// bigList is a list of more than size bytes: the rows of BTC and of topSymbol,
// the best of all, and as many others as it takes, each carrying pad bytes. They
// are in the order of the pairs, as the API serves a page.
func bigList(t *testing.T, kind string, size, pad int) []servedRow {
	t.Helper()
	row := listRoutes[kind].row
	best := row(topSymbol)
	switch {
	case best.Funding != nil:
		best.Funding.APR = decimalOf("99")
	case best.Spread != nil:
		best.Spread.NetSpreadPct = decimalOf("9")
	}
	rows := served(t, row("BTC/USDT:USDT"), best)
	total := 0
	for i := 0; total <= size; i++ {
		filler := served(t, row(fmt.Sprintf("C%05d/USDT:USDT", i)))[0]
		if pad > 0 {
			filler = padded(filler, pad)
		}
		rows = append(rows, filler)
		total += len(filler.raw)
	}
	return inPairOrder(rows)
}

// inPairOrder is rows in the order the API serves its pages in: that of the
// pairs, which is not the order of their rank.
func inPairOrder(rows []servedRow) []servedRow {
	rows = slices.Clone(rows)
	slices.SortStableFunc(rows, func(a, b servedRow) int { return strings.Compare(a.symbol, b.symbol) })
	return rows
}

func rawOf(rows []servedRow) []json.RawMessage {
	out := make([]json.RawMessage, len(rows))
	for i, r := range rows {
		out[i] = r.raw
	}
	return out
}

// replyPage answers with a page of a list, and where the next one starts.
func replyPage(w http.ResponseWriter, data any, next string) {
	w.Header().Set("Content-Type", "application/json")
	env := map[string]any{"data": data, "error": nil, "ts": apiNow.Format(time.RFC3339)}
	if next != "" {
		env["next"] = next
	}
	_ = json.NewEncoder(w).Encode(env)
}

// listOptions is how a fake API serves a list.
type listOptions struct {
	// onlyBySymbol is that the list of every symbol is more than any command may
	// read: a request that does not name a symbol is answered with that.
	onlyBySymbol bool
	// rowsPerPage and pageBytes cut a page short of the limit that a request
	// names, as an API may.
	rowsPerPage, pageBytes int
}

// listStats is what a fake API was asked and answered.
type listStats struct {
	mu sync.Mutex
	// pages are the requests for a page: the limit and cursor they carried.
	pages []url.Values
	// biggest is the largest reply, in bytes, of any request.
	biggest int
	// rows is how many rows were served in pages.
	rows int
}

// serveList answers a list route as the API does: the rows of a symbol it is
// asked for, or a page of at most the limit it is asked for, in the order of the
// pairs, with where the next page starts. The whole list at once is not served:
// there is no such request in what gembo sends.
func serveList(f *fakeAPI, kind string, rows []servedRow, o listOptions) *listStats {
	stats := &listStats{}
	f.on(listRoutes[kind].route, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if symbol, named := q["symbol"]; named {
			var kept []json.RawMessage
			for _, row := range rows {
				if len(symbol) == 1 && row.symbol == symbol[0] {
					kept = append(kept, row.raw)
				}
			}
			if kept == nil {
				kept = []json.RawMessage{}
			}
			reply(w, http.StatusOK, kept)
			return
		}
		if o.onlyBySymbol {
			writeOver(w, maxResponseBytes)
			return
		}
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 {
			fail(w, http.StatusBadRequest, "bad_request", "limit must be a whole number from 1 to 1000")
			return
		}
		start := 0
		if after := q.Get("after"); after != "" {
			if start, err = strconv.Atoi(after); err != nil {
				fail(w, http.StatusBadRequest, "bad_request", "after is not a cursor of this list")
				return
			}
		}
		if o.rowsPerPage > 0 {
			limit = min(limit, o.rowsPerPage)
		}
		end, size := start, 0
		for end < len(rows) && end-start < limit && (o.pageBytes == 0 || end == start || size+len(rows[end].raw) <= o.pageBytes) {
			size += len(rows[end].raw)
			end++
		}
		next := ""
		if end < len(rows) {
			next = strconv.Itoa(end)
		}
		var body bytes.Buffer
		replyPage(&bufferWriter{&body, w}, rawOf(rows[start:end]), next)
		stats.mu.Lock()
		stats.pages = append(stats.pages, q)
		stats.biggest = max(stats.biggest, body.Len())
		stats.rows += end - start
		stats.mu.Unlock()
	})
	return stats
}

// bufferWriter writes to a buffer, and the headers to a real writer.
type bufferWriter struct {
	buf *bytes.Buffer
	w   http.ResponseWriter
}

func (b *bufferWriter) Header() http.Header         { return b.w.Header() }
func (b *bufferWriter) WriteHeader(status int)      { b.w.WriteHeader(status) }
func (b *bufferWriter) Write(p []byte) (int, error) { b.buf.Write(p); return b.w.Write(p) }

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

// checkPaged is that every request for a page asked for as many rows as gembo
// does, and that each one carried the cursor the page before it ended with.
func (s *listStats) checkPaged(t *testing.T, wantPages int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if wantPages > 0 && len(s.pages) != wantPages {
		t.Errorf("%d pages were read, want %d", len(s.pages), wantPages)
	}
	for i, q := range s.pages {
		if q.Get("limit") != strconv.Itoa(opportunityPageRows) {
			t.Errorf("page %d asked for limit %q, want %d", i+1, q.Get("limit"), opportunityPageRows)
		}
		if (i == 0) != (q.Get("after") == "") {
			t.Errorf("page %d asked after %q: only the first has no cursor", i+1, q.Get("after"))
		}
	}
}

// A lookup of one pair names its symbol, so that the whole list is not what it
// reads: here the whole list is more than any command may read.
func TestOnePairIsReadBySymbolWhateverTheListHolds(t *testing.T) {
	const symbol = "BTC/USDT:USDT"
	funding := bigList(t, kindFunding, 1<<10, 0)
	spread := bigList(t, kindSpread, 1<<10, 0)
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
			serveList(f, kindFunding, funding, listOptions{onlyBySymbol: true})
			serveList(f, kindSpread, spread, listOptions{onlyBySymbol: true})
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

// A list that is more than a reply may hold is read a page at a time: the
// commands that need every row of it, the list and a REF, ask for pages and
// nothing else, and rank what they read, since a page is not ranked.
func TestAListLargerThanAReplyIsReadByPages(t *testing.T) {
	for _, kind := range []string{kindFunding, kindSpread} {
		t.Run(kind, func(t *testing.T) {
			rows := bigList(t, kind, maxResponseBytes+1<<20, 0)
			f := edgeAPI(t)
			stats := serveList(f, kind, rows, listOptions{})
			wantPages := (len(rows) + opportunityPageRows - 1) / opportunityPageRows
			if wantPages < 10 {
				t.Fatalf("the list is %d rows, a test of pages needs more", len(rows))
			}

			r := f.run("", "opportunities", kind, "-short", "-limit", "3")
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, fmt.Sprintf("showing 3 of %d matching", len(rows)))
			// The row that is last in the order of the pairs is first in rank.
			if first := lineAfter(t, r.stdout, "REF"); !strings.Contains(first, topSymbol) {
				t.Errorf("the first row is %q, want that of %s, the best ranked", first, topSymbol)
			}
			stats.checkPaged(t, wantPages)
			if stats.rows != len(rows) {
				t.Errorf("%d rows were served, want every row once: %d", stats.rows, len(rows))
			}
			if stats.biggest > maxResponseBytes/4 {
				t.Errorf("the largest page is %d bytes, want it far under %d", stats.biggest, maxResponseBytes)
			}
			for _, c := range f.askedFor("GET", "/v1/arbitrage/"+kind) {
				if !strings.Contains(c.Path, "limit="+strconv.Itoa(opportunityPageRows)) {
					t.Errorf("a request for %s is not for a page", c.Path)
				}
			}

			// A REF is a hash of the key, so that finding its row reads every row,
			// the last page included.
			args := refOpen(refOf(keyOf(t, rows, topSymbol)))
			if kind == kindSpread {
				args = refOpen(refOf(keyOf(t, rows, topSymbol)), "-target-spread", "0.05")
			}
			before := len(stats.pages)
			r = f.run("y\n", args...)
			wantCode(t, r, 0)
			if len(createCalls(f)) != 1 {
				t.Fatalf("create calls = %d, want 1\n%s", len(createCalls(f)), r.stderr)
			}
			if got := len(stats.pages) - before; got != wantPages {
				t.Errorf("a REF read %d pages, want every one of %d", got, wantPages)
			}
		})
	}
}

// keyOf is the key of the row of a symbol.
func keyOf(t *testing.T, rows []servedRow, symbol string) string {
	t.Helper()
	for _, row := range rows {
		if row.symbol == symbol {
			var a Arbitrage
			if err := json.Unmarshal(row.raw, &a); err != nil {
				t.Fatal(err)
			}
			return a.Key
		}
	}
	t.Fatalf("no row of %s", symbol)
	return ""
}

// lineAfter is the first line after the first one that contains marker, or the
// first line that contains it when it is the table's header.
func lineAfter(t *testing.T, out, marker string) string {
	t.Helper()
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if strings.Contains(line, marker) && i+1 < len(lines) {
			return lines[i+1]
		}
	}
	t.Fatalf("no %q in\n%s", marker, out)
	return ""
}

// The list is read whatever it comes to: more than the bound it had before it
// was read by pages, which was 8 times that of a reply (issue #231).
func TestAListOverTheOldBoundIsRead(t *testing.T) {
	if testing.Short() {
		t.Skip("reads a list of more than 64 MiB")
	}
	for _, kind := range []string{kindFunding, kindSpread} {
		t.Run(kind, func(t *testing.T) {
			rows := bigList(t, kind, oldListBytes, 1<<20)
			total := 0
			for _, row := range rows {
				total += len(row.raw)
			}
			if total <= oldListBytes {
				t.Fatalf("the list is %d bytes, want more than %d", total, oldListBytes)
			}
			f := edgeAPI(t)
			// A page holds a few of the 1 MiB rows, as it may of rows that have grown.
			stats := serveList(f, kind, rows, listOptions{pageBytes: 4 << 20})

			r := f.run("", "opportunities", kind, "-short", "-limit", "3")
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, fmt.Sprintf("showing 3 of %d matching", len(rows)))
			if first := lineAfter(t, r.stdout, "REF"); !strings.Contains(first, topSymbol) {
				t.Errorf("the first row is %q, want that of %s", first, topSymbol)
			}
			if stats.rows != len(rows) || stats.biggest > maxResponseBytes {
				t.Errorf("%d of %d rows were served, the largest page was %d bytes (a reply may hold %d)", stats.rows, len(rows), stats.biggest, maxResponseBytes)
			}

			args := refOpen(refOf(keyOf(t, rows, topSymbol)))
			if kind == kindSpread {
				args = refOpen(refOf(keyOf(t, rows, topSymbol)), "-target-spread", "0.05")
			}
			r = f.run("y\n", args...)
			wantCode(t, r, 0)
			if len(createCalls(f)) != 1 {
				t.Fatalf("create calls = %d, want 1\n%s", len(createCalls(f)), r.stderr)
			}
		})
	}
}

// Every reply has the same bound, a page of a list as well as any other; and a
// command says that it stopped at it.
func TestNoReplyMayHoldMoreThanTheBound(t *testing.T) {
	f := opportunitiesAPI(t)
	f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) { writeOver(w, maxResponseBytes) })
	f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) { writeOver(w, maxResponseBytes) })

	r := f.run("", "opportunities", "funding")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, fmt.Sprintf("GET /v1/arbitrage/funding reply: more than %d bytes", maxResponseBytes))

	r = f.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, fmt.Sprintf("GET /v1/positions reply: more than %d bytes", maxResponseBytes))
}

// An API that never ends its list cannot keep a command reading.
func TestAListThatNeverEndsIsStopped(t *testing.T) {
	row := served(t, fundingOpp("BTC/USDT:USDT", "bybit", "okx", "1", "0.5", false, time.Second))
	for name, tc := range map[string]struct {
		cursor func(n int) string // the cursor of the n-th page
		want   string
	}{
		"the same cursor again": {func(int) string { return "same" }, `sent the cursor "same" twice`},
		"a cursor for ever":     {func(n int) string { return fmt.Sprint("page", n) }, fmt.Sprintf("more than %d pages", maxOpportunityPages)},
	} {
		t.Run(name, func(t *testing.T) {
			f := opportunitiesAPI(t)
			var mu sync.Mutex
			n := 0
			f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				n++
				next := tc.cursor(n)
				mu.Unlock()
				replyPage(w, rawOf(row), next)
			})
			r := f.run("", "opportunities", "funding")
			wantCode(t, r, 1)
			mustContain(t, "stderr", r.stderr, tc.want)
			if name == "a cursor for ever" && n != maxOpportunityPages {
				t.Errorf("%d pages were read, want it to stop at %d", n, maxOpportunityPages)
			}
		})
	}
}

// What the API serves in pages is ranked here: highest APR first, whatever the
// order of the pairs and the size of a page, and a tie keeps the order of the
// pairs; and rows without the body of their kind are counted across the pages.
func TestOpportunitiesOfManyPagesAreRankedHere(t *testing.T) {
	funding := served(t,
		fundingOpp("A/USDT:USDT", "bybit", "okx", "5", "3", true, time.Second),
		fundingOpp("B/USDT:USDT", "bybit", "okx", "30", "28", true, time.Second),
		fundingOpp("C/USDT:USDT", "bybit", "okx", "5", "3", true, time.Second),
		Arbitrage{Type: ArbitrageTypeFunding, Symbol: "D/USDT:USDT", UpdatedAt: apiNow}, // no funding body
		fundingOpp("E/USDT:USDT", "bybit", "okx", "12", "10", true, time.Second),
		fundingOpp("F/USDT:USDT", "bybit", "okx", "5", "3", true, time.Second),
		fundingOpp("G/USDT:USDT", "bybit", "okx", "40", "38", true, time.Second),
	)
	spread := served(t,
		spreadOpp("A/USDT:USDT", "bybit", "okx", "0.3", "0.2", "0.1", time.Second),
		spreadOpp("B/USDT:USDT", "bybit", "okx", "0.9", "0.2", "0.7", time.Second),
		spreadOpp("C/USDT:USDT", "bybit", "okx", "0.3", "0.2", "0.1", time.Second),
		spreadOpp("D/USDT:USDT", "bybit", "okx", "0.5", "0.2", "0.3", time.Second),
	)
	for name, tc := range map[string]struct {
		kind    string
		rows    []servedRow
		perPage int
		want    []string
		left    string
	}{
		"funding in pages of two":  {kindFunding, funding, 2, []string{"G", "B", "E", "A", "C", "F"}, "1 row(s) without the funding data"},
		"funding in a page":        {kindFunding, funding, 100, []string{"G", "B", "E", "A", "C", "F"}, "1 row(s) without the funding data"},
		"funding in pages of one":  {kindFunding, funding, 1, []string{"G", "B", "E", "A", "C", "F"}, "1 row(s) without the funding data"},
		"spread in pages of three": {kindSpread, spread, 3, []string{"B", "D", "A", "C"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := opportunitiesAPI(t)
			serveList(f, tc.kind, tc.rows, listOptions{rowsPerPage: tc.perPage})
			r := f.run("", "-json", "opportunities", tc.kind)
			wantCode(t, r, 0)
			var got []string
			for _, s := range shownSymbols(t, r) {
				got = append(got, strings.TrimSuffix(s, "/USDT:USDT"))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
			r = f.run("", "opportunities", tc.kind, "-short")
			wantCode(t, r, 0)
			if tc.left != "" {
				mustContain(t, "stdout", r.stdout, tc.left)
			}
		})
	}
}
