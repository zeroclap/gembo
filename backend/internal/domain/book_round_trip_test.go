package domain

// The exit spread of an opportunity and the book round trip (issue #236).

import (
	"math/rand"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func dd(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// The example of issue #61, as ExitSpreadPct computes it: closing sells the
// long leg at 99.90 and buys the short leg back at 100.40.
func TestExitSpreadOf(t *testing.T) {
	got := ExitSpreadOf(dd("99.90"), dd("100.40"))
	if !got.Valid || got.Decimal.StringFixed(4) != "0.4993" {
		t.Errorf("exit spread = %v, want 0.4993", got)
	}
	// A leg that is cheaper to close on is a negative cost: the formula has no
	// floor.
	if got := ExitSpreadOf(dd("101"), dd("100")); !got.Valid || !got.Decimal.IsNegative() {
		t.Errorf("exit spread of a crossed pair = %v, want a negative one", got)
	}
}

// ExitSpreadPct, which the spread monitor, an armed deal and a deal's exit
// snapshot use, is the same arithmetic: an opportunity and a position cannot
// disagree on a pair of quotes.
func TestExitSpreadOfIsExitSpreadPct(t *testing.T) {
	long, short := exitQuote("99.90", "100.00", 0), exitQuote("100.30", "100.40", 0)
	want, err := ExitSpreadPct(long, short, exitNow, DefaultQualityPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if got := ExitSpreadOf(long.Bid, short.Ask); !got.Valid || !got.Decimal.Equal(want) {
		t.Errorf("ExitSpreadOf = %v, ExitSpreadPct = %s", got, want)
	}
}

// A quote with no midpoint has no spread, and is not 0.
func TestExitSpreadOfWithoutAMidpoint(t *testing.T) {
	for name, quotes := range map[string][2]string{
		"both zero":     {"0", "0"},
		"both negative": {"-2", "-1"},
		"a sum of zero": {"-1", "1"},
	} {
		if got := ExitSpreadOf(dd(quotes[0]), dd(quotes[1])); got.Valid {
			t.Errorf("%s: exit spread = %v, want none", name, got)
		}
	}
}

func TestBookRoundTrip(t *testing.T) {
	entry := dd("0.3988035892323031")
	exit := decimal.NewNullDecimal(dd("0.796812749003984"))
	got := BookRoundTrip(entry, exit)
	if !got.Valid || !got.Decimal.Equal(entry.Sub(exit.Decimal)) || got.Decimal.StringFixed(4) != "-0.3980" {
		t.Errorf("book round trip = %v, want entry less exit, -0.3980", got)
	}
	// An opportunity from before the exit spread was served is not free to close.
	if got := BookRoundTrip(entry, decimal.NullDecimal{}); got.Valid {
		t.Errorf("book round trip with no exit spread = %v, want none", got)
	}
}

// Opening and closing right now loses the two legs' bid-ask widths to the books,
// whatever the gap between the venues (issue #160). At the same two quotes the
// exit spread is always the wider, so the book round trip is always negative.
// The widths are over the midpoint, and each spread has a midpoint of its own,
// so it is the sum of the widths only to second order: the basis times the
// difference of the widths over the midpoints.
func TestBookRoundTripOfRandomQuotes(t *testing.T) {
	rnd := rand.New(rand.NewSource(236))
	cents := func(lo, hi int) decimal.Decimal { return decimal.New(int64(lo+rnd.Intn(hi-lo+1)), -2) }
	two, eps := decimal.NewFromInt(2), dd("0.000000000001")

	for i := 0; i < 5000; i++ {
		longBid := cents(100_00, 90_000_00)
		widthL, widthS := cents(1, 300), cents(1, 300)
		// The short leg's bid is the long leg's ask plus the basis, which is
		// negative as often as it is positive.
		basis := cents(-5_00, 5_00)
		longAsk := longBid.Add(widthL)
		shortBid := longAsk.Add(basis)
		shortAsk := shortBid.Add(widthS)
		if !shortBid.IsPositive() {
			continue
		}

		midIn, midOut := shortBid.Add(longAsk).Div(two), shortAsk.Add(longBid).Div(two)
		entry := shortBid.Sub(longAsk).Div(midIn).Mul(dd("100"))
		exit := ExitSpreadOf(longBid, shortAsk)
		if !exit.Valid {
			t.Fatalf("no exit spread for bids %s %s asks %s %s", longBid, shortBid, longAsk, shortAsk)
		}
		trip := BookRoundTrip(entry, exit)

		if !exit.Decimal.GreaterThan(entry) {
			t.Fatalf("exit %s is not above entry %s: long %s/%s, short %s/%s", exit.Decimal, entry, longBid, longAsk, shortBid, shortAsk)
		}
		if !trip.Decimal.IsNegative() {
			t.Fatalf("book round trip %s is not negative", trip.Decimal)
		}
		// entry - exit = -(widths)/midOut + basis*(widthS - widthL)/(2*midIn*midOut), in
		// fractions: the sum of the widths, and the second-order term.
		widths := widthL.Add(widthS)
		second := basis.Mul(widthS.Sub(widthL)).Div(two.Mul(midIn).Mul(midOut))
		want := widths.Div(midOut).Neg().Add(second).Mul(dd("100"))
		if got := trip.Decimal; got.Sub(want).Abs().GreaterThan(eps.Mul(dd("100"))) {
			t.Fatalf("book round trip %s, want %s (widths %s over mid %s, second-order term %s)", got, want, widths, midOut, second)
		}
		// And the second-order term is small beside the widths: it is the basis
		// times a difference of widths, over the midpoint squared.
		if bound := widths.Div(midOut).Mul(basis.Abs()).Div(midIn); second.Abs().GreaterThan(bound.Add(eps)) {
			t.Fatalf("second-order term %s is not within %s", second, bound)
		}
	}
}

// With no basis between the venues (the short bid is the long ask) the book
// round trip is the sum of the widths over the exit's midpoint, exactly.
func TestBookRoundTripWithNoBasisIsTheSumOfTheWidths(t *testing.T) {
	longBid, longAsk := dd("100.00"), dd("100.10")
	shortBid, shortAsk := dd("100.10"), dd("100.30")
	entry := shortBid.Sub(longAsk).Div(shortBid.Add(longAsk).Div(decimal.NewFromInt(2))).Mul(dd("100"))
	trip := BookRoundTrip(entry, ExitSpreadOf(longBid, shortAsk))
	widths, mid := dd("0.10").Add(dd("0.20")), shortAsk.Add(longBid).Div(decimal.NewFromInt(2))
	want := widths.Div(mid).Mul(dd("100")).Neg()
	if !trip.Valid || trip.Decimal.Sub(want).Abs().GreaterThan(dd("0.0000000001")) {
		t.Errorf("book round trip = %v, want %s", trip, want)
	}
}

// The exit spread and the book round trip are shown and nothing more: they are
// not in the net edge, and no bound of a deal holds against them (issue #236,
// from the decisions of #160).
func TestExitFiguresAreInNoBoundAndNoNetEdge(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	minAPR, minSpread, minTop := dd("10"), dd("0.05"), dd("1000")
	bounds := DealBounds{MinNetAPR: &minAPR, MinNetSpread: &minSpread, MinTopUSD: &minTop, MaxOfferAgeMs: 5000}

	quote := QuoteTimes{SourceTime: now.Add(-time.Second), ReceivedAt: now.Add(-time.Second)}
	funding := Arbitrage{Type: ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT", Funding: &FundingArbitrage{
		Long: ArbitrageLeg{ExchangeID: "bybit", Quote: quote}, Short: ArbitrageLeg{ExchangeID: "okx", Quote: quote},
		OpenSpread: dd("0.03"), Fees: ArbitrageFees{NetAPRAfterFees: dd("9.5")}, EntryTopUSD: decimal.NewNullDecimal(dd("5000")),
	}}
	spread := Arbitrage{Type: ArbitrageTypeSpread, Symbol: "BTC/USDT:USDT", Spread: &SpreadArbitrage{
		BuyExchangeID: "bybit", SellExchangeID: "okx", BuyQuote: quote, SellQuote: quote,
		SpreadPct: dd("0.3"), NetSpreadPct: dd("0.08"), EntryTopUSD: decimal.NewNullDecimal(dd("500")),
	}}

	for name, a := range map[string]Arbitrage{"funding": funding, "spread": spread} {
		wantEdge, _ := a.NetEdge()
		wantShort := bounds.Shortfall(a, now)
		if wantShort == nil {
			t.Fatalf("%s: the fixture meets every bound, so the test says nothing", name)
		}
		// Whatever the books cost to close, the answer is the same.
		for _, exit := range []string{"0.001", "5", "-1"} {
			b := a
			if a.Funding != nil {
				f := *a.Funding
				f.ExitSpread = decimal.NewNullDecimal(dd(exit))
				f.BookRoundTripPct = BookRoundTrip(f.OpenSpread, f.ExitSpread)
				b.Funding = &f
			} else {
				s := *a.Spread
				s.ExitSpreadPct = decimal.NewNullDecimal(dd(exit))
				s.BookRoundTripPct = BookRoundTrip(s.SpreadPct, s.ExitSpreadPct)
				b.Spread = &s
			}
			if edge, _ := b.NetEdge(); !edge.Equal(wantEdge) {
				t.Errorf("%s, exit %s: net edge %s, want %s", name, exit, edge, wantEdge)
			}
			if got := bounds.Shortfall(b, now); got == nil || *got != *wantShort {
				t.Errorf("%s, exit %s: shortfall %+v, want %+v", name, exit, got, wantShort)
			}
		}
	}
}
