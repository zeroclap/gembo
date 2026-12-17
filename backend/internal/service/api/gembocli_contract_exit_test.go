package api

// The exit spread and the book round trip of an opportunity (issue #236), from
// the route to the built gembo. The route serves what the worker stored, so the
// rows here carry them as the worker writes them, and the checks rebuild them
// from the quotes the route serves, with arithmetic of their own.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var (
	exitTwo     = decimal.NewFromInt(2)
	exitHundred = decimal.NewFromInt(100)
)

// overMid is (hi - lo) over the midpoint of the two, in percent: a spread, as
// the entry and the exit are each measured.
func overMid(hi, lo decimal.Decimal) decimal.Decimal {
	return hi.Sub(lo).Div(hi.Add(lo).Div(exitTwo)).Mul(exitHundred)
}

// closable is a funding opportunity as the worker writes it: its books as given
// and the three spreads worked out of them.
func closable(symbol, longEx, shortEx string, longBid, longAsk, shortBid, shortAsk string) domain.Arbitrage {
	a := contractFundingOpp(symbol, longEx, shortEx, "10.95", "10.74", "0", time.Second)
	f := a.Funding
	f.Long.Bid, f.Long.Ask, f.Short.Bid, f.Short.Ask = dec(longBid), dec(longAsk), dec(shortBid), dec(shortAsk)
	f.OpenSpread = overMid(f.Short.Bid, f.Long.Ask)
	f.ExitSpread = domain.ExitSpreadOf(f.Long.Bid, f.Short.Ask)
	f.BookRoundTripPct = domain.BookRoundTrip(f.OpenSpread, f.ExitSpread)
	return identified(a)
}

func closableSpread(symbol, buyEx, sellEx string, buyBid, buyAsk, sellBid, sellAsk string) domain.Arbitrage {
	a := contractSpreadOpp(symbol, buyEx, sellEx, "0", "0", time.Second)
	s := a.Spread
	s.BuyBid, s.BuyAsk, s.SellBid, s.SellAsk = dec(buyBid), dec(buyAsk), dec(sellBid), dec(sellAsk)
	s.MidPrice = s.BuyAsk.Add(s.SellBid).Div(exitTwo)
	s.SpreadAbs = s.SellBid.Sub(s.BuyAsk)
	s.SpreadPct = overMid(s.SellBid, s.BuyAsk)
	s.NetSpreadPct = s.SpreadPct.Sub(s.Fees.RoundTripFeesPct)
	s.ExitSpreadPct = domain.ExitSpreadOf(s.BuyBid, s.SellAsk)
	s.BookRoundTripPct = domain.BookRoundTrip(s.SpreadPct, s.ExitSpreadPct)
	return identified(a)
}

func decimalOfJSON(t *testing.T, what string, v any) decimal.Decimal {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%s is %T (%v), want a decimal string", what, v, v)
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		t.Fatalf("%s = %q: %v", what, s, err)
	}
	return d
}

func TestGemboCLIShowsTheExitSpreadOfEveryOpportunity(t *testing.T) {
	// BTC's books are tight, ETH's wide.
	btc := closable("BTC/USDT:USDT", "bybit", "okx", "61000.1", "61000.5", "61020", "61020.4")
	eth := closable("ETH/USDT:USDT", "gate", "binance", "3000", "3003", "3010", "3014")
	btcSpread := closableSpread("BTC/USDT:USDT", "bybit", "okx", "61000.1", "61000.5", "61190", "61190.4")
	ethSpread := closableSpread("ETH/USDT:USDT", "gate", "binance", "3000", "3003", "3010", "3014")
	// An opportunity the worker stored before the exit spread was served.
	old := contractFundingOpp("SOL/USDT:USDT", "gate", "okx", "5", "4", "0.01", time.Second)
	old = identified(old)

	st := &mockStore{arbitrages: []domain.Arbitrage{btc, eth, old, btcSpread, ethSpread}}
	srv := gemboServer(t, newTestHandler(newMockPositionStore(), st))
	cli := func(args ...string) cliRun { return runGembo(t, srv.URL, "", args...) }

	t.Run("funding rebuilds from the served quotes", func(t *testing.T) {
		rows := oneJSON[[]map[string]any](t, cli("-json", "opportunities", "funding"))
		if len(rows) != 3 {
			t.Fatalf("rows = %d, want 3", len(rows))
		}
		for _, row := range rows {
			f := hasKeys(t, "funding", row["funding"], "long", "short", "open_spread", "exit_spread", "book_round_trip_pct")
			if row["symbol"] == "SOL/USDT:USDT" {
				if f["exit_spread"] != nil || f["book_round_trip_pct"] != nil {
					t.Errorf("an old offer is served with %v and %v, want nulls", f["exit_spread"], f["book_round_trip_pct"])
				}
				continue
			}
			long, short := f["long"].(map[string]any), f["short"].(map[string]any)
			open := decimalOfJSON(t, "open_spread", f["open_spread"])
			exit := decimalOfJSON(t, "exit_spread", f["exit_spread"])
			trip := decimalOfJSON(t, "book_round_trip_pct", f["book_round_trip_pct"])

			// Closing sells the long leg at its bid and buys the short leg back at its ask.
			want := overMid(decimalOfJSON(t, "short ask", short["ask"]), decimalOfJSON(t, "long bid", long["bid"]))
			if !exit.Equal(want) {
				t.Errorf("%v: exit_spread = %s, want %s from the served bid and ask", row["symbol"], exit, want)
			}
			if !trip.Equal(open.Sub(exit)) {
				t.Errorf("%v: book_round_trip_pct = %s, want open_spread less exit_spread, %s", row["symbol"], trip, open.Sub(exit))
			}
			if !exit.GreaterThan(open) || !trip.IsNegative() {
				t.Errorf("%v: exit %s, open %s, book round trip %s: want exit above open and a negative round trip", row["symbol"], exit, open, trip)
			}
		}
	})

	t.Run("spread rebuilds from the served quotes", func(t *testing.T) {
		rows := oneJSON[[]map[string]any](t, cli("-json", "opportunities", "spread"))
		if len(rows) != 2 {
			t.Fatalf("rows = %d, want 2", len(rows))
		}
		for _, row := range rows {
			s := hasKeys(t, "spread", row["spread"], "buy_bid", "sell_ask", "buy_ask", "sell_bid", "spread_pct", "exit_spread_pct", "book_round_trip_pct")
			entry := decimalOfJSON(t, "spread_pct", s["spread_pct"])
			exit := decimalOfJSON(t, "exit_spread_pct", s["exit_spread_pct"])
			trip := decimalOfJSON(t, "book_round_trip_pct", s["book_round_trip_pct"])

			// The buy venue is the long leg: sold at its bid, and the sell venue bought back at its ask.
			if want := overMid(decimalOfJSON(t, "sell_ask", s["sell_ask"]), decimalOfJSON(t, "buy_bid", s["buy_bid"])); !exit.Equal(want) {
				t.Errorf("%v: exit_spread_pct = %s, want %s from the served bid and ask", row["symbol"], exit, want)
			}
			if want := overMid(decimalOfJSON(t, "sell_bid", s["sell_bid"]), decimalOfJSON(t, "buy_ask", s["buy_ask"])); !entry.Equal(want) {
				t.Errorf("%v: spread_pct = %s, want %s from the served prices", row["symbol"], entry, want)
			}
			if !trip.Equal(entry.Sub(exit)) {
				t.Errorf("%v: book_round_trip_pct = %s, want spread_pct less exit_spread_pct, %s", row["symbol"], trip, entry.Sub(exit))
			}
			if !exit.GreaterThan(entry) || !trip.IsNegative() {
				t.Errorf("%v: exit %s, entry %s, book round trip %s: want exit above entry and a negative round trip", row["symbol"], exit, entry, trip)
			}
		}
	})

	t.Run("gembo shows what the route served", func(t *testing.T) {
		shown := func(d decimal.NullDecimal) string { return d.Decimal.Round(4).String() + "%" }
		r := cli("opportunities", "funding", "-symbol", "BTC")
		r.want(t, 0, "exit spread "+shown(btc.Funding.ExitSpread)+", book round trip "+shown(btc.Funding.BookRoundTripPct))
		// An old offer is not free to close.
		cli("opportunities", "funding", "-symbol", "SOL").want(t, 0, "exit spread —, book round trip —")

		r = cli("opportunities", "spread", "-symbol", "ETH")
		r.want(t, 0, "exit spread "+shown(ethSpread.Spread.ExitSpreadPct)+" now (the unit of a target and stop-loss), book round trip "+shown(ethSpread.Spread.BookRoundTripPct),
			"ask 3003, bid 3000", "bid 3010, ask 3014")
		cli("opportunities", "spread", "-short").want(t, 0, "EXIT", "BOOK RT")
		cli("opportunities", "funding", "-short").want(t, 0, "BOOK RT")
	})

	t.Run("the filter and the sort on the book round trip", func(t *testing.T) {
		// BTC loses about 0.001% to its books, ETH about 0.23%, SOL's is not known.
		for _, kind := range []string{"funding", "spread"} {
			r := cli("opportunities", kind, "-short", "-min-book-rt", "-0.1")
			r.want(t, 0, "BTC/USDT")
			if strings.Contains(r.stdout, "ETH/USDT") || strings.Contains(r.stdout, "SOL/USDT") {
				t.Errorf("%s: -min-book-rt -0.1 keeps a row that loses more, or one that does not say:\n%s", kind, r.stdout)
			}
		}
		r := cli("opportunities", "funding", "-short", "-sort", "book-rt")
		r.want(t, 0, "cheapest book round trip first")
		at := func(s string) int { return strings.Index(r.stdout, s+"/USDT") }
		if at("BTC") >= at("ETH") || at("ETH") >= at("SOL") {
			t.Errorf("rows are not cheapest first, an unknown one last:\n%s", r.stdout)
		}
	})
}

// The lists are ranked as they were: by APR, and by net spread, and what is
// recommended is what was: the exit spread and the book round trip are shown and
// nothing more (the decisions of #160).
func TestOpportunityListsAreNotRankedOrRecommendedByTheExitSpread(t *testing.T) {
	// Each pair: the better edge is the one whose books are wide.
	wideFunding := closable("WIDE/USDT:USDT", "bybit", "okx", "100", "100.4", "100.8", "101.2")
	wideFunding.Funding.APR = dec("30")
	tightFunding := closable("TIGHT/USDT:USDT", "bybit", "okx", "100", "100.01", "100.2", "100.21")
	tightFunding.Funding.APR = dec("10")
	// Its entry costs, so that it is not recommended, with the figures or without.
	tightFunding.Funding.OpenSpread = dec("-0.01")
	wideSpread := closableSpread("WIDE/USDT:USDT", "bybit", "okx", "100", "100.4", "101", "101.4")
	wideSpread.Spread.NetSpreadPct = dec("0.5")
	tightSpread := closableSpread("TIGHT/USDT:USDT", "bybit", "okx", "100", "100.01", "100.5", "100.51")
	tightSpread.Spread.NetSpreadPct = dec("0.2")

	// The same rows as stored before the figures were served.
	unserved := func(a domain.Arbitrage) domain.Arbitrage {
		if a.Funding != nil {
			f := *a.Funding
			f.ExitSpread, f.BookRoundTripPct = decimal.NullDecimal{}, decimal.NullDecimal{}
			a.Funding = &f
		} else {
			s := *a.Spread
			s.ExitSpreadPct, s.BookRoundTripPct = decimal.NullDecimal{}, decimal.NullDecimal{}
			a.Spread = &s
		}
		return a
	}

	read := func(rows []domain.Arbitrage, route string) pageReply {
		h := newTestHandler(newMockPositionStore(), &mockStore{arbitrages: rows})
		p, code := getPage(t, h, route)
		if code != 200 {
			t.Fatalf("%s: status %d", route, code)
		}
		return p
	}
	flags := func(p pageReply) []bool {
		var out []bool
		for _, row := range p.Data {
			out = append(out, row.Funding != nil && row.Funding.Recommended)
		}
		return out
	}

	for name, tc := range map[string]struct {
		route       string
		with        []domain.Arbitrage
		best, rest  string
		recommended []bool
	}{
		"funding": {"/v1/arbitrage/funding", []domain.Arbitrage{tightFunding, wideFunding}, wideFunding.OfferKey, tightFunding.OfferKey, []bool{true, false}},
		"spread":  {"/v1/arbitrage/spread", []domain.Arbitrage{tightSpread, wideSpread}, wideSpread.OfferKey, tightSpread.OfferKey, []bool{false, false}},
	} {
		t.Run(name, func(t *testing.T) {
			with := read(tc.with, tc.route)
			without := read([]domain.Arbitrage{unserved(tc.with[0]), unserved(tc.with[1])}, tc.route)
			if got := with.keys(); len(got) != 2 || got[0] != tc.best || got[1] != tc.rest {
				t.Errorf("order with the figures = %v, want the best edge first, as ranked: %v", got, []string{tc.best, tc.rest})
			}
			if a, b := with.keys(), without.keys(); strings.Join(a, ",") != strings.Join(b, ",") {
				t.Errorf("order with the figures %v differs from the order without them %v", a, b)
			}
			if a, b := flags(with), flags(without); !slices.Equal(a, b) || !slices.Equal(a, tc.recommended) {
				t.Errorf("recommended with the figures %v, without them %v, want %v", a, b, tc.recommended)
			}
		})
	}
}
