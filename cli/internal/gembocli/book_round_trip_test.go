package gembocli

// The exit spread and the book round trip of an opportunity (issue #236): the
// API works them out, and gembo shows them, filters on one and sorts by it. An
// offer from before they were served has none, and shows — and not 0.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// withExit gives an opportunity what the API serves of closing it right now:
// the exit spread and the book round trip, as it worked them out, and for a
// spread opportunity the two prices that closing uses.
func withExit(a Arbitrage, exit, bookRT string) Arbitrage {
	e, rt := decimal.NewNullDecimal(decimalOf(exit)), decimal.NewNullDecimal(decimalOf(bookRT))
	switch {
	case a.Funding != nil:
		a.Funding.ExitSpread, a.Funding.BookRoundTripPct = e, rt
	case a.Spread != nil:
		a.Spread.BuyBid, a.Spread.SellAsk = decimalOf("60990"), decimalOf("61200")
		a.Spread.ExitSpreadPct, a.Spread.BookRoundTripPct = e, rt
	}
	return a
}

// roundTripFunding is four funding rows, ranked by APR as AAA, BBB, CCC, DDD,
// whose book round trips are -0.35, -0.05, not known and -0.2.
func roundTripFunding() []Arbitrage {
	row := func(base, apr, exit, rt string) Arbitrage {
		a := fundingOpp(base+"/USDT:USDT", "bybit", "okx", apr, apr, false, time.Second)
		if exit == "" {
			return a // an offer from before the exit spread was served
		}
		return withExit(a, exit, rt)
	}
	return []Arbitrage{
		row("AAA", "10", "0.40", "-0.35"),
		row("BBB", "9", "0.10", "-0.05"),
		row("CCC", "8", "", ""),
		row("DDD", "7", "0.25", "-0.2"),
	}
}

func roundTripSpread() []Arbitrage {
	row := func(base, net, exit, rt string) Arbitrage {
		a := spreadOpp(base+"/USDT:USDT", "bybit", "okx", "0.31", "0.22", net, time.Second)
		if exit == "" {
			return a
		}
		return withExit(a, exit, rt)
	}
	return []Arbitrage{
		row("AAA", "0.3", "0.66", "-0.35"),
		row("BBB", "0.2", "0.36", "-0.05"),
		row("CCC", "0.1", "", ""),
		row("DDD", "0.0", "0.51", "-0.2"),
	}
}

func roundTripAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, roundTripFunding())
	f.onData("GET /v1/arbitrage/spread", http.StatusOK, roundTripSpread())
	return f
}

// line is the one line of text that contains want.
func line(t *testing.T, text, want string) string {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, want) {
			return l
		}
	}
	t.Fatalf("no line contains %q:\n%s", want, text)
	return ""
}

// bases are the coins of the rows that -json printed, in order.
func bases(t *testing.T, r result) []string {
	t.Helper()
	var out []string
	for _, s := range shownSymbols(t, r) {
		out = append(out, strings.TrimSuffix(s, "/USDT:USDT"))
	}
	return out
}

func TestFundingBlockShowsTheExitSpreadAndTheBookRoundTrip(t *testing.T) {
	f := roundTripAPI(t)
	r := f.run("", "opportunities", "funding", "-symbol", "AAA")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "open spread 0.0311%; exit spread 0.4%, book round trip -0.35%")

	// An offer from before they were served is not shown as free.
	r = f.run("", "opportunities", "funding", "-symbol", "CCC")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "open spread 0.0311%; exit spread —, book round trip —")
	mustNotContain(t, "stdout", r.stdout, "book round trip 0%")
}

func TestFundingShortHasABookRoundTripColumn(t *testing.T) {
	f := roundTripAPI(t)
	r := f.run("", "opportunities", "funding", "-short")
	wantCode(t, r, 0)
	header := line(t, r.stdout, "OPEN SPREAD")
	if strings.Index(header, "BOOK RT") < strings.Index(header, "OPEN SPREAD") || !strings.Contains(header, "BOOK RT") {
		t.Errorf("header %q, want BOOK RT after OPEN SPREAD", header)
	}
	// Columns: REF SYMBOL LONG SHORT APR PAID 7D NET APR NET RATE 8H OPEN SPREAD BOOK RT
	// (PAID 7D is — for these rows, as one word).
	for base, want := range map[string]string{"AAA": "-0.35%", "BBB": "-0.05%", "CCC": "—", "DDD": "-0.2%"} {
		fields := strings.Fields(line(t, r.stdout, base+"/USDT"))
		if len(fields) < 11 || fields[9] != want {
			t.Errorf("%s: book round trip column = %v, want %q", base, fields, want)
		}
	}
}

func TestMinBookRTKeepsRowsThatLoseAtMostThat(t *testing.T) {
	for name, tc := range map[string]struct {
		kind string
		args []string
		want []string
	}{
		"funding, a limit":              {"funding", []string{"-min-book-rt", "-0.3"}, []string{"BBB", "DDD"}},
		"funding, a row at the limit":   {"funding", []string{"-min-book-rt", "-0.35"}, []string{"AAA", "BBB", "DDD"}},
		"funding, only the cheapest":    {"funding", []string{"-min-book-rt", "-0.1"}, []string{"BBB"}},
		"funding, 0 hides every row":    {"funding", []string{"-min-book-rt", "0"}, nil},
		"funding, with another filter":  {"funding", []string{"-min-book-rt", "-0.3", "-min-apr", "8"}, []string{"BBB"}},
		"spread, a limit":               {"spread", []string{"-min-book-rt", "-0.3"}, []string{"BBB", "DDD"}},
		"spread, a row at the limit":    {"spread", []string{"-min-book-rt", "-0.35"}, []string{"AAA", "BBB", "DDD"}},
		"spread, with another filter":   {"spread", []string{"-min-book-rt", "-0.3", "-min-net-spread", "0.1"}, []string{"BBB"}},
		"without it, every row is kept": {"funding", nil, []string{"AAA", "BBB", "CCC", "DDD"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := roundTripAPI(t)
			r := f.run("", append([]string{"-json", "opportunities", tc.kind}, tc.args...)...)
			wantCode(t, r, 0)
			if got := bases(t, r); !sameList(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
		})
	}
}

// A value that is not known is not taken as enough: an offer with no book round
// trip fails the minimum, as one with no top does.
func TestMinBookRTHidesARowWithNoBookRoundTrip(t *testing.T) {
	f := roundTripAPI(t)
	r := f.run("", "opportunities", "funding", "-min-book-rt", "-100")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "AAA/USDT", "BBB/USDT", "DDD/USDT", "3 matching of 4 in all")
	mustNotContain(t, "stdout", r.stdout, "CCC/USDT")
}

func TestSortByBookRoundTripPutsTheCheapestFirstAndUnknownLast(t *testing.T) {
	f := roundTripAPI(t)
	r := f.run("", "-json", "opportunities", "funding", "-sort", "book-rt")
	wantCode(t, r, 0)
	if got, want := bases(t, r), []string{"BBB", "DDD", "AAA", "CCC"}; !sameList(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}

	// The cut-off comes after the sort, so that -limit keeps the cheapest.
	r = f.run("", "opportunities", "funding", "-sort", "book-rt", "-limit", "2", "-short")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "cheapest book round trip first", "BBB/USDT", "DDD/USDT", "showing 2 of 4 matching")
	mustNotContain(t, "stdout", r.stdout, "AAA/USDT", "CCC/USDT")

	// The API's order is what apr gives, and the column does not change it.
	r = f.run("", "-json", "opportunities", "funding", "-sort", "apr")
	wantCode(t, r, 0)
	if got, want := bases(t, r), []string{"AAA", "BBB", "CCC", "DDD"}; !sameList(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

func TestSpreadShortHasExitAndBookRoundTripColumns(t *testing.T) {
	f := roundTripAPI(t)
	r := f.run("", "opportunities", "spread", "-short")
	wantCode(t, r, 0)
	header := line(t, r.stdout, "NET SPREAD")
	for _, col := range []string{"SPREAD", "EXIT", "BOOK RT", "FEES", "NET SPREAD"} {
		if !strings.Contains(header, col) {
			t.Errorf("header %q lacks %q", header, col)
		}
	}
	// Columns: REF SYMBOL BUY SELL BUY-ASK SELL-BID SPREAD EXIT BOOK-RT FEES NET.
	for base, want := range map[string][]string{
		"AAA": {"0.31%", "0.66%", "-0.35%", "0.22%", "0.3%"},
		"CCC": {"0.31%", "—", "—", "0.22%", "0.1%"},
	} {
		row := strings.Fields(line(t, r.stdout, base+"/USDT"))
		if len(row) < 11 {
			t.Fatalf("%s: row %v is too short", base, row)
		}
		for i, w := range want {
			if row[6+i] != w {
				t.Errorf("%s: columns %v, want %v", base, row[6:11], want)
				break
			}
		}
	}
}

func TestSpreadBlockShowsTheExitSpreadAndThePricesClosingUses(t *testing.T) {
	f := roundTripAPI(t)
	r := f.run("", "opportunities", "spread", "-symbol", "AAA")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"exit spread 0.66% now (the unit of a target and stop-loss), book round trip -0.35%",
		"ask 61000.5, bid 60990", "bid 61190, ask 61200")

	// An offer from before the closing prices were served.
	r = f.run("", "opportunities", "spread", "-symbol", "CCC")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"exit spread — now (the unit of a target and stop-loss), book round trip —",
		"ask 61000.5, bid —", "bid 61190, ask —")
}

func TestJSONPassesTheNewFieldsThrough(t *testing.T) {
	f := roundTripAPI(t)
	for kind, fields := range map[string][]string{
		"funding": {"exit_spread", "book_round_trip_pct"},
		"spread":  {"buy_bid", "sell_ask", "exit_spread_pct", "book_round_trip_pct"},
	} {
		r := f.run("", "-json", "opportunities", kind, "-symbol", "AAA")
		wantCode(t, r, 0)
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("%s: stdout is not one opportunity: %v\n%s", kind, err, r.stdout)
		}
		var body map[string]any
		if err := json.Unmarshal(rows[0][kind], &body); err != nil {
			t.Fatalf("%s: no body: %v\n%s", kind, err, r.stdout)
		}
		for _, name := range fields {
			if _, ok := body[name]; !ok {
				t.Errorf("%s: -json lacks %q:\n%s", kind, name, r.stdout)
			}
		}
		if got := body["book_round_trip_pct"]; got != "-0.35" {
			t.Errorf("%s: book_round_trip_pct = %v, want the API's -0.35", kind, got)
		}
	}
	// An old offer's nulls stay nulls.
	r := f.run("", "-json", "opportunities", "funding", "-symbol", "CCC")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `"exit_spread": null`, `"book_round_trip_pct": null`)
}

func TestTheOpenConfirmationShowsTheExitSpread(t *testing.T) {
	// A funding opportunity, then a spread one, each with what the API served.
	f := openAPI(t, "live", true)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, []Arbitrage{
		withExit(fundingOpp("BTC/USDT:USDT", "bybit", "okx", "20.5", "18.2", true, 2*time.Second), "0.0333", "-0.0022"),
	})
	f.onData("GET /v1/arbitrage/spread", http.StatusOK, []Arbitrage{
		withExit(spreadOpp("BTC/USDT:USDT", "bybit", "okx", "0.31", "0.22", "0.09", 2*time.Second), "0.66", "-0.35"),
	})

	r := f.run("n\n", openArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"edge      net APR after fees 18.2% (APR 20.5%, net rate 0.03% per 8h, open spread 0.0311%, exit spread 0.0333%, book round trip -0.0022%)")

	r = f.run("n\n", with("-target-spread", "0.05")...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"edge      net spread 0.09% (spread 0.31% less round-trip fees 0.22%)",
		"exit      spread 0.66% now (target and stop-loss are in this unit), book round trip -0.35%")
}

func TestTheOpenConfirmationShowsAnOldOfferWithoutAnExitSpread(t *testing.T) {
	f := edgeAPI(t) // its rows are from before the exit spread was served
	r := f.run("n\n", openArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "open spread 0.0311%, exit spread —, book round trip —)")

	r = f.run("n\n", with("-target-spread", "0.05")...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "exit      spread — now (target and stop-loss are in this unit), book round trip —")
	mustNotContain(t, "stdout", r.stdout, "spread 0% now")
}
