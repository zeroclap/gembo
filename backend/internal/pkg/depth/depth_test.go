package depth

import (
	"testing"

	"github.com/shopspring/decimal"
)

// The base units in one BTC contract.
var (
	okxBTC  = dec("0.01")
	gateBTC = dec("0.0001")
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// levels takes price, contracts pairs.
func levels(pairs ...string) []Level {
	var out []Level
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, Level{Price: dec(pairs[i]), Amount: dec(pairs[i+1])})
	}
	return out
}

// same reports whether a nullable value is want, "" meaning null.
func same(got decimal.NullDecimal, want string) bool {
	if want == "" {
		return !got.Valid
	}
	return got.Valid && got.Decimal.Round(6).Equal(dec(want))
}

func show(d decimal.NullDecimal) string {
	if !d.Valid {
		return "null"
	}
	return d.Decimal.Round(6).String()
}

func TestFill(t *testing.T) {
	// Three OKX levels of 1, 2 and 3 BTC; the mid is 100.
	asks := levels("101", "100", "102", "200", "103", "300")
	bids := levels("99", "100", "98", "200", "97", "300")
	// The same three levels as Gate states them.
	gateAsks := levels("101", "10000", "102", "20000", "103", "30000")

	for name, tc := range map[string]struct {
		levels       []Level
		contractSize decimal.Decimal
		qty          string
		filled       string
		exhausted    bool
		avg, worst   string
		impact, over string
	}{
		"inside the best level": {asks, okxBTC, "0.5", "0.5", false, "101", "101", "1", ""},
		"the best level whole":  {asks, okxBTC, "1", "1", false, "101", "101", "1", ""},
		// 1 at 101 and 1 at 102.
		"two levels": {asks, okxBTC, "2", "2", false, "101.5", "102", "1.5", ""},
		// 1 at 101, 2 at 102 and 3 at 103 is 614 for 6.
		"all of it": {asks, okxBTC, "6", "6", false, "102.333333", "103", "2.333333", ""},
		// A sell is measured downwards, and costs as much.
		"the bids": {bids, okxBTC, "2", "2", false, "98.5", "98", "1.5", ""},
		// Read as base units, OKX's levels would fill 6 BTC at 101.
		"Gate's contract": {gateAsks, gateBTC, "2", "2", false, "101.5", "102", "1.5", ""},
		// 6 are there; the other 2 would cost more than 103, so the impact is
		// more than that of 614 + 2 * 103 = 820 for 8.
		"exhausted": {asks, okxBTC, "8", "6", true, "", "", "", "2.5"},
		// The bids' bound: 586 + 2 * 97 = 780 for 8.
		"exhausted on the bids": {bids, okxBTC, "8", "6", true, "", "", "", "2.5"},
		"no levels":             {nil, okxBTC, "1", "0", true, "", "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Fill(tc.levels, dec("100"), tc.contractSize, dec(tc.qty))
			if err != nil {
				t.Fatal(err)
			}
			if !got.Filled.Equal(dec(tc.filled)) || got.Exhausted != tc.exhausted {
				t.Errorf("filled %s exhausted %v, want %s %v", got.Filled, got.Exhausted, tc.filled, tc.exhausted)
			}
			if !same(got.AvgPrice, tc.avg) || !same(got.WorstPrice, tc.worst) {
				t.Errorf("avg %s worst %s, want %q %q", show(got.AvgPrice), show(got.WorstPrice), tc.avg, tc.worst)
			}
			if !same(got.ImpactPct, tc.impact) || !same(got.ImpactOverPct, tc.over) {
				t.Errorf("impact %s over %s, want %q %q", show(got.ImpactPct), show(got.ImpactOverPct), tc.impact, tc.over)
			}
		})
	}
}

// What lies beyond the best price is the impact less half the bid-ask width:
// here the best prices are 99 and 101 and the mid 100, so half the width is 1 %.
func TestFillBeyondTheBestPrice(t *testing.T) {
	asks := levels("101", "100", "102", "200")
	bids := levels("99", "100", "98", "200")
	for name, tc := range map[string]struct {
		levels []Level
		qty    string
		want   string
	}{
		"inside the best level":   {asks, "0.5", "0"},
		"a buy into the second":   {asks, "2", "0.5"},
		"a sell into the second":  {bids, "2", "0.5"},
		"more than the book has":  {asks, "4", ""},
		"a sell the book has not": {bids, "4", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Fill(tc.levels, dec("100"), okxBTC, dec(tc.qty))
			if err != nil {
				t.Fatal(err)
			}
			if !same(got.BeyondBestPct, tc.want) {
				t.Errorf("beyond the best price %s, want %q", show(got.BeyondBestPct), tc.want)
			}
		})
	}
}

// A size that fills exactly the levels there are is filled, not exhausted.
func TestFillOfExactlyWhatRestsIsNotExhausted(t *testing.T) {
	got, err := Fill(levels("101", "1", "102", "1"), dec("100"), gateBTC, dec("0.0002"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Exhausted || !same(got.AvgPrice, "101.5") {
		t.Errorf("got %+v", got)
	}
}

func TestFillRefusesWhatItCannotWalk(t *testing.T) {
	asks := levels("101", "1")
	for name, tc := range map[string]struct{ mid, contractSize, qty string }{
		"no size":                {"100", "0.01", "0"},
		"a negative size":        {"100", "0.01", "-1"},
		"an unknown contract":    {"100", "0", "1"},
		"an unknown middle":      {"0", "0.01", "1"},
		"a negative contract":    {"100", "-0.01", "1"},
		"a negative middle":      {"-100", "0.01", "1"},
		"nothing known at all":   {"0", "0", "0"},
		"no size, no other data": {"100", "1", "0"},
	} {
		if got, err := Fill(asks, dec(tc.mid), dec(tc.contractSize), dec(tc.qty)); err == nil {
			t.Errorf("%s: got %+v, want an error", name, got)
		}
	}
}

func TestWithin(t *testing.T) {
	bids := levels(
		"100", "2",
		"99.95", "3", // within 0.1% of 100
		"99.5", "50", // outside
	)
	// 1 contract = 0.5 of the base asset: (100*2 + 99.95*3) * 0.5
	got := Within(Bids, bids, dec("0.5"), dec("0.1"))
	if want := dec("249.925"); !got.Equal(want) {
		t.Errorf("got %s, want %s", got, want)
	}
	asks := levels("100", "1", "100.05", "1", "101", "9")
	if got := Within(Asks, asks, dec("1"), dec("0.1")); !got.Equal(dec("200.05")) {
		t.Errorf("asks: got %s, want 200.05", got)
	}
	// 2 contracts of 0.01 BTC at 100 are 2 of value, not 200.
	if got := Within(Asks, levels("100", "2"), okxBTC, dec("1")); !got.Equal(dec("2")) {
		t.Errorf("OKX's contract: got %s, want 2", got)
	}
	if got := Within(Asks, levels("100", "2"), gateBTC, dec("1")); !got.Equal(dec("0.02")) {
		t.Errorf("Gate's contract: got %s, want 0.02", got)
	}
	if got := Within(Bids, nil, dec("1"), dec("0.1")); !got.IsZero() {
		t.Errorf("an empty book rests %s", got)
	}
	// A level on the wrong side of the best price is not resting liquidity.
	if got := Within(Bids, levels("100", "1", "100.01", "1"), dec("1"), dec("0.1")); !got.Equal(dec("100")) {
		t.Errorf("a bid above the best was counted: %s", got)
	}
}

func TestWalkPair(t *testing.T) {
	// The long leg on OKX, the short leg on Gate, 1 BTC at each level.
	long := Book{Bids: levels("99", "100", "98", "100"), Asks: levels("101", "100", "102", "100"), ContractSize: okxBTC}
	short := Book{Bids: levels("109", "10000", "108", "10000"), Asks: levels("111", "10000", "112", "10000"), ContractSize: gateBTC}

	w, err := WalkPair(long, short, dec("2"))
	if err != nil {
		t.Fatal(err)
	}
	// The long buys the asks and later sells the bids; the short sells the bids
	// and later buys the asks.
	for name, tc := range map[string]struct {
		got  Result
		want string
	}{
		"long in": {w.LongIn, "101.5"}, "short in": {w.ShortIn, "108.5"},
		"long out": {w.LongOut, "98.5"}, "short out": {w.ShortOut, "111.5"},
	} {
		if !same(tc.got.AvgPrice, tc.want) {
			t.Errorf("%s: avg %s, want %s", name, show(tc.got.AvgPrice), tc.want)
		}
	}
	// (108.5 - 101.5) / 105 and (98.5 - 111.5) / 105.
	if !same(w.EntrySpreadPct, "6.666667") || !same(w.ExitSpreadPct, "-12.380952") {
		t.Errorf("entry %s exit %s", show(w.EntrySpreadPct), show(w.ExitSpreadPct))
	}
	// The middle of each book's best bid and ask, which the impacts are from.
	if !w.LongMid.Equal(dec("100")) || !w.ShortMid.Equal(dec("110")) {
		t.Errorf("mids %s and %s, want 100 and 110", w.LongMid, w.ShortMid)
	}
}

// An exhausted leg takes its spread with it, and only its own.
func TestWalkPairHasNoSpreadForAnExhaustedLeg(t *testing.T) {
	one := dec("1")
	long := Book{Bids: levels("99", "10"), Asks: levels("101", "1"), ContractSize: one}
	short := Book{Bids: levels("109", "10"), Asks: levels("111", "10"), ContractSize: one}

	w, err := WalkPair(long, short, dec("2"))
	if err != nil {
		t.Fatal(err)
	}
	if !w.LongIn.Exhausted || w.EntrySpreadPct.Valid {
		t.Errorf("entry: exhausted %v, spread %s", w.LongIn.Exhausted, show(w.EntrySpreadPct))
	}
	if w.LongOut.Exhausted || !w.ExitSpreadPct.Valid {
		t.Errorf("exit: exhausted %v, spread %s", w.LongOut.Exhausted, show(w.ExitSpreadPct))
	}
}

func TestWalkPairNeedsBothSidesAndContractSizes(t *testing.T) {
	good := Book{Bids: levels("99", "1"), Asks: levels("101", "1"), ContractSize: dec("1")}
	noAsks, noBids, noSize := good, good, good
	noAsks.Asks, noBids.Bids, noSize.ContractSize = nil, nil, decimal.Zero

	for name, books := range map[string][2]Book{
		"long without asks":           {noAsks, good},
		"long without bids":           {noBids, good},
		"short without asks":          {good, noAsks},
		"short without bids":          {good, noBids},
		"long without contract size":  {noSize, good},
		"short without contract size": {good, noSize},
	} {
		if _, err := WalkPair(books[0], books[1], dec("1")); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
