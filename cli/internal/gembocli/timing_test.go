package gembocli

import (
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// waitTiming is the pair of issue #366 ten minutes before the payment.
func waitTiming() *FundingTiming {
	at := apiNow.Add(10 * time.Minute)
	until, before := at.Add(time.Minute), at.Add(time.Hour)
	return &FundingTiming{
		LongNext:  &FundingDue{At: at, PaymentPct: decimalOf("-0.1")},
		ShortNext: &FundingDue{At: at.Add(20 * time.Minute), PaymentPct: decimalOf("0.02")},
		Next:      &FundingDue{At: at, PaymentPct: decimalOf("-0.1")}, CycleHours: 8,
		Entry: &FundingEntry{Advice: FundingEnterWait, AfterPaymentAt: &at, WaitUntil: &until, EnterBefore: &before, SavesPct: nullDecimalOf("0.08")},
	}
}

func timedRowsAPI(t *testing.T, timing *FundingTiming) *fakeAPI {
	t.Helper()
	f := simulateAPI(t)
	row := fundingOpp("BTC/USDT:USDT", "bybit", "okx", "20", "10", true, time.Second)
	row.Funding.Timing = timing
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, []Arbitrage{row})
	return f
}

func TestTheListSaysWhenToEnter(t *testing.T) {
	f := timedRowsAPI(t, waitTiming())
	r := f.run("", "opportunities", "funding")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"enter wait until "+ts(apiNow.Add(11*time.Minute))+" (in 11m): saves 0.08%, if you enter before the next payment at "+ts(apiNow.Add(70*time.Minute)),
		// Each leg at its own time.
		"next of each leg: long -0.1% at "+ts(apiNow.Add(10*time.Minute)), "short +0.02% at "+ts(apiNow.Add(30*time.Minute)))
	r = f.run("", "opportunities", "funding", "-short")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "ENTER", ts(apiNow.Add(11*time.Minute))+" saves 0.08%")
}

func TestEntryTextNeverTakesUnknownForNow(t *testing.T) {
	for name, tc := range map[string]struct {
		timing      *FundingTiming
		long, short string
	}{
		"now":         {&FundingTiming{Entry: &FundingEntry{Advice: FundingEnterNow}}, "now: no payment ahead leaves it below where it began", "now"},
		"pays":        {&FundingTiming{Entry: &FundingEntry{Advice: FundingEntryPays}}, "no advice: this direction pays over a whole cycle", "pays"},
		"not served":  {nil, noValue, noValue},
		"no interval": {&FundingTiming{Unknown: FundingTimingNoInterval}, "no advice: a venue does not state how often a leg is paid", noValue},
		"no time":     {&FundingTiming{Unknown: FundingTimingNoTime}, "no advice: a venue does not state when a leg is next paid", noValue},
		"no rate":     {&FundingTiming{Unknown: FundingTimingNoRate}, "no advice: a leg has no fresh funding rate", noValue},
		"a new one":   {&FundingTiming{Unknown: "a\x1bnew"}, "no advice: a?new", noValue},
	} {
		if got := entryText(tc.timing, apiNow); got != tc.long {
			t.Errorf("%s: %q, want %q", name, got, tc.long)
		}
		if got := entryShort(tc.timing); got != tc.short {
			t.Errorf("%s: in a column %q, want %q", name, got, tc.short)
		}
	}
}

func TestSimulateALaterEntry(t *testing.T) {
	f := timedRowsAPI(t, waitTiming())
	enter := apiNow.Add(11 * time.Minute)
	res := fundingSimulation()
	res.EnterAt = &enter
	res.EnterNow = &LoopSimulation{DurationHours: decimalOf("30"), NetPnlUsd: nullDecimalOf("-2.58"), NetPnlPct: nullDecimalOf("-0.0026434426")}
	res.WaitingGainUsd = nullDecimalOf("0.78")
	res.HoldSimulation.Rows[1].Avoidable = true
	res.RecentPayments = FundingRecent{Payments: []PaidPayment{
		{At: apiNow.Add(-time.Hour), ShortPct: nullDecimalOf("0.02"), NetPct: decimalOf("0.02")},
		{At: apiNow.Add(-2 * time.Hour), LongPct: nullDecimalOf("-0.1"), ShortPct: nullDecimalOf("0.02"), NetPct: decimalOf("-0.08")},
	}}
	f.onData("POST /v1/arbitrage/funding/simulate", http.StatusOK, res)

	r := f.run("", append(simulateFundingArgs, "-enter-at", "2020-03-01T11:11:00+01:00")...)
	wantCode(t, r, 0)
	if got := onePost(t, f, "/v1/arbitrage/funding/simulate")["enter_at"]; got != "2020-03-01T10:11:00Z" {
		t.Errorf("enter_at = %v", got)
	}
	mustContain(t, "stdout", r.stdout, "Entered at "+ts(enter), "enter        wait until", "(avoidable: close before it)",
		"Entered now and closed at the same time: -2.58 (-0.2643% of the size); waiting makes a difference of +0.78",
		"paid lately", "not due", "-0.08%")

	wantCode(t, f.run("", append(simulateFundingArgs, "-enter-at", "08:01")...), 2)
}

func TestShowSaysWhatLeavingComesTo(t *testing.T) {
	charge := apiNow.Add(10 * time.Minute)
	made := charge.Add(4 * time.Hour)
	exit := FundingExit{
		Charge: FundingDue{At: charge, PaymentPct: decimalOf("-0.08"), PaymentUSD: nullDecimalOf("-0.8")}, CloseBefore: charge.Add(-time.Minute),
		LowestAt: charge, LowestPct: decimalOf("-0.08"), MadeUpAt: &made, CompareUntil: charge.Add(8 * time.Hour),
		ClosePct: decimalOf("0.14"), HoldPct: decimalOf("0.2"), ReopenFrom: charge.Add(time.Minute),
		RoundTripFeesPct: nullDecimalOf("0.21"), BookCostPct: nullDecimalOf("0.01"), ReopenCostPct: nullDecimalOf("0.22"), ReopenPct: nullDecimalOf("0.06"),
	}
	show := func(timing *FundingTiming, recent *FundingRecent) string {
		f := newFakeAPI(t)
		f.onData("GET /v1/positions/pos-a", http.StatusOK, PositionView{Position: holding("0.5", "0.5"), FundingTiming: timing, RecentPayments: recent})
		f.onData("GET /v1/positions/pos-a/orders", http.StatusOK, []any{})
		r := f.run("", "positions", "show", "pos-a")
		wantCode(t, r, 0)
		return r.stdout
	}

	timing := waitTiming()
	timing.Entry, timing.Exit = nil, &exit
	out := show(timing, &FundingRecent{Missing: []FundingMissing{{ExchangeID: "okx", Side: "short", Reason: FundingGap}}})
	mustContain(t, "stdout", out, "net charge  -0.08% (-0.8 USD) at "+ts(charge)+" (in 10m), made up for by "+ts(made),
		"close for good before "+ts(charge.Add(-time.Minute))+": +0.14%", "hold: +0.2%",
		"reopen from "+ts(charge.Add(time.Minute))+": +0.06%, after a second round trip of 0.22% (fees 0.21%, books 0.01% as they are now)",
		"paid lately  —: okx (short) has a gap in its history")
	mustNotContain(t, "stdout", out, "with the payments after it")

	exit.MadeUpAt, exit.ReopenPct, exit.ReopenCostPct, exit.BookCostPct = nil, decimal.NullDecimal{}, decimal.NullDecimal{}, decimal.NullDecimal{}
	exit.LowestAt, exit.LowestPct = charge.Add(time.Hour), decimalOf("-0.1")
	mustContain(t, "stdout", show(timing, nil), "not made up for within the 8h cycle", "with the payments after it down to -0.1%",
		"unknown, the cost of a second round trip is not known (fees 0.21%, books unknown)")

	mustContain(t, "stdout", show(&FundingTiming{CycleHours: 8}, nil), "no net charge in the next 8h at today's rates")
	mustContain(t, "stdout", show(&FundingTiming{Unknown: FundingTimingNoRate}, nil), "leaving     no advice: a leg has no fresh funding rate")
	mustNotContain(t, "stdout", show(nil, nil), "leaving", "next funding", "paid lately")
}
