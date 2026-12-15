package gembocli

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func nullDecimalOf(s string) decimal.NullDecimal {
	if s == "" {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(decimalOf(s))
}

// paidHistory is what a pair paid a year over the last day and 7 days, in how
// many of 21 periods the wrong way, and the current APR over the 7 days' one.
func paidHistory(day, week string, against int, ratio string) *FundingPaid {
	of := 21
	return &FundingPaid{
		PaidAPR24h: nullDecimalOf(day), PaidAPR7d: nullDecimalOf(week),
		Window24h: FundingWindow{Complete: true}, Window7d: FundingWindow{Complete: true},
		AgainstBuckets7d: &against, Buckets7d: &of, CurrentVsPaid7d: nullDecimalOf(ratio),
	}
}

// youngHistory covers the last day and not the last 7.
func youngHistory(day string) *FundingPaid {
	return &FundingPaid{
		PaidAPR24h: nullDecimalOf(day),
		Window24h:  FundingWindow{Complete: true},
		Window7d: FundingWindow{Missing: []FundingMissing{
			{ExchangeID: "okx", Side: "short", Reason: FundingListedAfterWindowStart},
		}},
	}
}

func paidOpp(symbol, apr string, h *FundingPaid) Arbitrage {
	o := fundingOpp(symbol, "bybit", "okx", apr, "1", true, time.Second)
	o.Funding.History = h
	return o
}

// paidRows are in the order of the API, highest APR first.
func paidRows() []Arbitrage {
	return []Arbitrage{
		paidOpp("PEPE/USDT:USDT", "40", youngHistory("50")),
		paidOpp("ETH/USDT:USDT", "30", paidHistory("40", "25", 5, "1.2")),
		paidOpp("BTC/USDT:USDT", "20", paidHistory("30", "10", 0, "2")),
		paidOpp("WBTC/USDT:USDT", "8", paidHistory("-4", "-5", 21, "-1.6")),
		paidOpp("DOGE/USDT:USDT", "5", nil),
	}
}

func paidAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, paidRows())
	return f
}

// lineWith is the one line of text that holds s.
func lineWith(t *testing.T, text, s string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, s) {
			return line
		}
	}
	t.Fatalf("no line holds %q:\n%s", s, text)
	return ""
}

func TestOpportunitiesFundingShowsWhatEachPairPaid(t *testing.T) {
	f := paidAPI(t)
	r := f.run("", "opportunities", "funding", "-symbol", "ETH")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "highest APR first", "APR 30%", "paid 24h 40%, paid 7d 25% (APR); against 7d 5/21")

	// A window that is not covered is a dash, not a 0, and so is a pair the
	// API has no history for.
	r = f.run("", "opportunities", "funding", "-symbol", "PEPE")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "paid 24h 50%, paid 7d — (APR); against 7d —")
	r = f.run("", "opportunities", "funding", "-symbol", "DOGE")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "paid 24h —, paid 7d — (APR); against 7d —")
}

func TestOpportunitiesFundingShortShowsOnlyWhatWasPaidOver7Days(t *testing.T) {
	f := paidAPI(t)
	r := f.run("", "opportunities", "funding", "-short")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "PAID 7D")
	mustNotContain(t, "stdout", r.stdout, "24H", "AGAINST", "against 7d")
	for symbol, want := range map[string][]string{
		"ETH/USDT:USDT":  {"30%", "25%"},
		"WBTC/USDT:USDT": {"8%", "-5%"},
		"PEPE/USDT:USDT": {"40%", "—"},
		"DOGE/USDT:USDT": {"5%", "—"},
	} {
		// REF SYMBOL LONG SHORT APR PAID-7D
		cells := strings.Fields(lineWith(t, r.stdout, symbol))
		if len(cells) < 6 || cells[4] != want[0] || cells[5] != want[1] {
			t.Errorf("%s: cells = %q, want APR %s and paid 7d %s", symbol, cells, want[0], want[1])
		}
	}
}

func TestOpportunitiesFundingFiltersAndSortsOnWhatWasPaid(t *testing.T) {
	const pepe, eth, btc, wbtc, doge = "PEPE/USDT:USDT", "ETH/USDT:USDT", "BTC/USDT:USDT", "WBTC/USDT:USDT", "DOGE/USDT:USDT"
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"the order of the API":     {[]string{"-sort", "apr"}, []string{pepe, eth, btc, wbtc, doge}},
		"complete only":            {[]string{"-complete-only"}, []string{eth, btc, wbtc}},
		"a minimum, inclusive":     {[]string{"-min-paid-apr-7d", "10"}, []string{eth, btc}},
		"a higher minimum":         {[]string{"-min-paid-apr-7d", "10.5"}, []string{eth}},
		"a negative minimum":       {[]string{"-min-paid-apr-7d", "-10"}, []string{eth, btc, wbtc}},
		"never the wrong way":      {[]string{"-max-against-7d", "0"}, []string{btc}},
		"a few times":              {[]string{"-max-against-7d", "5"}, []string{eth, btc}},
		"the loosest":              {[]string{"-max-against-7d", "21"}, []string{eth, btc, wbtc}},
		"most paid first":          {[]string{"-sort", "paid7d"}, []string{eth, btc, wbtc, pepe, doge}},
		"a limit, after sorting":   {[]string{"-sort", "paid7d", "-limit", "2"}, []string{eth, btc}},
		"with the other filters":   {[]string{"-sort", "paid7d", "-min-apr", "8", "-max-against-7d", "21"}, []string{eth, btc, wbtc}},
		"nothing paid that much":   {[]string{"-min-paid-apr-7d", "100"}, []string{}},
		"filters on paid together": {[]string{"-complete-only", "-min-paid-apr-7d", "0", "-max-against-7d", "1"}, []string{btc}},
	} {
		t.Run(name, func(t *testing.T) {
			f := paidAPI(t)
			r := f.run("", append([]string{"-json", "opportunities", "funding"}, tc.args...)...)
			wantCode(t, r, 0)
			if got := shownSymbols(t, r); !sameList(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpportunitiesFundingSaysHowItIsSorted(t *testing.T) {
	f := paidAPI(t)
	r := f.run("", "opportunities", "funding", "-sort", "paid7d", "-short")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "most paid over 7 days first")
	mustNotContain(t, "stdout", r.stdout, "highest APR first")
	if strings.Index(r.stdout, "ETH/USDT") > strings.Index(r.stdout, "BTC/USDT") {
		t.Errorf("the screen is not sorted:\n%s", r.stdout)
	}
}

func TestOpportunitiesFundingJSONKeepsWhyAWindowIsNotCovered(t *testing.T) {
	f := paidAPI(t)
	r := f.run("", "-json", "opportunities", "funding", "-symbol", "PEPE")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `"paid_apr_7d": null`, `"reason": "listed_after_window_start"`)
}

func TestOpportunitiesFundingWatchKeepsTheFiltersAndTheSort(t *testing.T) {
	answers := []http.HandlerFunc{answer(http.StatusOK, paidRows()), answer(http.StatusOK, paidRows())}
	r, _, _ := watch(t, false, "GET /v1/arbitrage/funding", answers,
		"opportunities", "funding", "-watch", "-interval", "1ms", "-short", "-complete-only", "-sort", "paid7d")
	wantCode(t, r, 0)
	mustNotContain(t, "stdout", r.stdout, "PEPE", "DOGE")
	if n := strings.Count(r.stdout, "most paid over 7 days first"); n != 2 {
		t.Errorf("readings = %d, want 2:\n%s", n, r.stdout)
	}
	for _, reading := range strings.Split(r.stdout, "--- ")[1:] {
		eth, btc := strings.Index(reading, "ETH/USDT"), strings.Index(reading, "BTC/USDT:USDT")
		if eth < 0 || btc < 0 || eth > btc {
			t.Errorf("a reading is not sorted:\n%s", reading)
		}
	}
}

// simulatePaidAPI serves a simulation of long bybit, short okx on BTC, whose
// opportunity has the given APR and history, and whose result the given range.
func simulatePaidAPI(t *testing.T, apr string, h *FundingPaid, paid FundingRange24h) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, []Arbitrage{paidOpp("BTC/USDT:USDT", apr, h)})
	res := fundingSimulation()
	res.FundingRange24h = paid
	f.onData("POST /v1/arbitrage/funding/simulate", http.StatusOK, res)
	return f
}

func wholeRange() FundingRange24h {
	return FundingRange24h{
		// The mean of three has the digits of a division.
		MinRate8h: nullDecimalOf("0.000075"), MaxRate8h: nullDecimalOf("0.00012"), MeanRate8h: nullDecimalOf("0.0000983333333333"),
		CurrentRate8h: decimalOf("0.0003"),
	}
}

func TestSimulateFundingShowsWhatThePairPaid(t *testing.T) {
	f := simulatePaidAPI(t, "20", paidHistory("30", "10", 3, "2"), wholeRange())
	r := f.run("", simulateFundingArgs...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"paid         24h 30%, 7d 10% (APR; current APR 20%); against 7d 3/21",
		"paid per 8h  0.0075% to 0.012%, mean 0.0098%, over the last 24h; net rate now 0.03%")
	mustNotContain(t, "stdout", r.stdout, "Warning", "is not known")
}

func TestSimulateFundingSaysWhatOfThePaidHistoryIsNotKnown(t *testing.T) {
	gap := []FundingMissing{{ExchangeID: "okx", Side: "short", Reason: FundingGap}}
	f := simulatePaidAPI(t, "20", youngHistory("50"), FundingRange24h{CurrentRate8h: decimalOf("0.0003"), Missing: gap})
	r := f.run("", simulateFundingArgs...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"paid         24h 50%, 7d — (APR; current APR 20%); against 7d —",
		"7d is not known: okx (short) was listed too recently",
		"paid per 8h  —: okx (short) has a gap in its history")
	// Nothing is known to have been paid too little.
	mustNotContain(t, "stdout", r.stdout, "Warning", "24h is not known")

	f = simulatePaidAPI(t, "20", nil, FundingRange24h{})
	r = f.run("", simulateFundingArgs...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "paid         —: the API has no history for this pair", "paid per 8h  —")
	mustNotContain(t, "stdout", r.stdout, "Warning")
}

func TestMissingTextNamesEveryReason(t *testing.T) {
	for reason, want := range map[FundingMissingReason]string{
		FundingNoHistory:              "bybit (long) has no funding history at the venue",
		FundingListedAfterWindowStart: "bybit (long) was listed too recently",
		FundingGap:                    "bybit (long) has a gap in its history",
		FundingNotYetBackfilled:       "bybit (long) has not been read far enough yet",
		"a_new\x1breason":             "bybit (long) a_new?reason",
	} {
		got := missingText([]FundingMissing{{ExchangeID: "bybit", Side: "long", Reason: reason}})
		if got != want {
			t.Errorf("%q: %q, want %q", reason, got, want)
		}
	}
}

func TestSimulateFundingWarnsWhenTheRateWasNotPaid(t *testing.T) {
	const warning = "Warning: the projection assumes a rate the pair has not paid recently"
	for name, tc := range map[string]struct {
		apr, paid, ratio string
		want             string // "" is no warning
	}{
		"more than 3 times what was paid": {"20", "5", "4", "the current APR is 4 times the 5% APR it paid."},
		"just over 3 times":               {"20", "6.2", "3.2258064516", "the current APR is 3.2 times the 6.2% APR it paid."},
		"3 times":                         {"30", "10", "3", ""},
		"less than it paid":               {"5", "10", "0.5", ""},
		"nothing paid":                    {"20", "0", "", "it paid 0% APR, nothing or the wrong way."},
		"paid the wrong way":              {"20", "-2", "-10", "it paid -2% APR, nothing or the wrong way."},
		"no APR to hold it against":       {"0", "-2", "0", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := simulatePaidAPI(t, tc.apr, paidHistory("1", tc.paid, 0, tc.ratio), wholeRange())
			r := f.run("", simulateFundingArgs...)
			wantCode(t, r, 0)
			if tc.want == "" {
				mustNotContain(t, "stdout", r.stdout, "Warning")
				return
			}
			mustContain(t, "stdout", r.stdout, warning, "over the last 7 days "+tc.want)
			// Paid, never earned: price moves and fees are not in it.
			mustNotContain(t, "stdout", r.stdout, "earned")
		})
	}
}
