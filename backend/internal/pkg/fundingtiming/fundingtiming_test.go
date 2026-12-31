package fundingtiming

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// at is a time of the day the examples are about, or of the next one.
func at(clock string) time.Time {
	t, err := time.Parse("2 15:04:05", clock)
	if err != nil {
		t, err = time.Parse("15:04", clock)
	}
	if err != nil {
		panic(err)
	}
	return time.Date(2026, 12, max(t.Day(), 1), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
}

func clock(t time.Time) string { return t.Format("2 15:04:05") }

func clockPtr(t *time.Time) string {
	if t == nil {
		return "null"
	}
	return clock(*t)
}

func leg(rate string, every int, next time.Time) Leg {
	return Leg{Known: true, Rate: dec(rate), IntervalHours: every, NextAt: next}
}

// issuePair is the pair of issue #366 at now: the short leg receives 0.02 %
// every hour and the long leg pays 0.10 % every 8 hours, at 00:00, 08:00, 16:00.
func issuePair(now time.Time) (long, short Leg) {
	return leg("0.001", 8, now.Truncate(8*time.Hour).Add(8*time.Hour)),
		leg("0.0002", 1, now.Truncate(time.Hour).Add(time.Hour))
}

func TestEntryOfTheIssuesExamples(t *testing.T) {
	for now, want := range map[string]struct {
		advice             domain.FundingEntryAdvice
		after, until, next string
		saves              string
	}{
		"07:50": {domain.FundingEnterWait, "1 08:00:00", "1 08:01:00", "1 09:00:00", "0.08"},
		"06:50": {domain.FundingEnterWait, "1 08:00:00", "1 08:01:00", "1 09:00:00", "0.06"},
		"02:50": {advice: domain.FundingEnterNow},
		"08:01": {advice: domain.FundingEnterNow},
	} {
		t.Run(now, func(t *testing.T) {
			long, short := issuePair(at(now))
			got := Entry(long, short, at(now))
			if got.Unknown != "" || got.CycleHours != 8 || got.Exit != nil {
				t.Fatalf("timing = %+v", got)
			}
			e := got.Entry
			if e.Advice != want.advice {
				t.Fatalf("advice = %q, want %q", e.Advice, want.advice)
			}
			if want.advice != domain.FundingEnterWait {
				if e.AfterPaymentAt != nil || e.WaitUntil != nil || e.EnterBefore != nil || e.SavesPct.Valid {
					t.Errorf("an entry now has %+v", e)
				}
				return
			}
			if clockPtr(e.AfterPaymentAt) != want.after || clockPtr(e.WaitUntil) != want.until || clockPtr(e.EnterBefore) != want.next ||
				!e.SavesPct.Decimal.Equal(dec(want.saves)) {
				t.Errorf("after %s, until %s, before %s, saves %s", clockPtr(e.AfterPaymentAt), clockPtr(e.WaitUntil), clockPtr(e.EnterBefore), e.SavesPct.Decimal)
			}
		})
	}
}

// What the advice claims is what the walk gives: entering at any moment of the
// cycle and closing at a fixed later time never beats the advised entry by more
// than it says.
func TestTheSavingIsTheBestEntryOfTheCycle(t *testing.T) {
	for minute := range 8 * 60 {
		now := at("00:00").Add(time.Duration(minute)*time.Minute + 90*time.Second)
		if now.Equal(at("1 08:00:30")) {
			continue // the charge of 08:00 is still counted: the test below
		}
		long, short := issuePair(now)
		p := pair{long: long, short: short, cycle: 8 * time.Hour}
		end := now.Add(16 * time.Hour)
		best := total(p.events(now, end))
		entered := best
		for m := range 8 * 60 {
			if v := total(p.events(now.Add(time.Duration(m)*time.Minute), end)); v.GreaterThan(best) {
				best = v
			}
		}
		saves := Entry(long, short, now).Entry.SavesPct.Decimal
		if !best.Sub(entered).Equal(saves) {
			t.Fatalf("at %s: the best entry makes %s more, the advice says %s", clock(now), best.Sub(entered), saves)
		}
	}
}

func TestALargePaymentThatIsReceivedIsEnteredBefore(t *testing.T) {
	// The hourly leg pays 0.02 % and the 8 h one receives 0.40 % at 08:00.
	long, short := leg("0.0002", 1, at("07:00")), leg("0.004", 8, at("08:00"))
	if got := Entry(long, short, at("07:50")).Entry; got.Advice != domain.FundingEnterNow {
		t.Errorf("just before it: %+v", got)
	}
	// Right after it, seven charges come before the next one.
	long.NextAt, short.NextAt = at("09:00"), at("16:00")
	got := Entry(long, short, at("08:01")).Entry
	if got.Advice != domain.FundingEnterWait || clockPtr(got.AfterPaymentAt) != "1 15:00:00" ||
		clockPtr(got.EnterBefore) != "1 16:00:00" || !got.SavesPct.Decimal.Equal(dec("0.14")) {
		t.Errorf("after it: %+v", got)
	}
}

func TestLegsPaidAtDifferentTimesAreKeptApart(t *testing.T) {
	// Both every 8 h, but four hours apart: long pays 0.01 % at 10:00, short
	// receives 0.03 % at 14:00.
	now := at("08:00")
	long, short := leg("0.0001", 8, at("10:00")), leg("0.0003", 8, at("14:00"))
	got := Entry(long, short, now)
	if clock(got.LongNext.At) != "1 10:00:00" || !got.LongNext.PaymentPct.Equal(dec("-0.01")) ||
		clock(got.ShortNext.At) != "1 14:00:00" || !got.ShortNext.PaymentPct.Equal(dec("0.03")) {
		t.Errorf("legs: %+v and %+v", got.LongNext, got.ShortNext)
	}
	if clock(got.Next.At) != "1 10:00:00" || !got.Next.PaymentPct.Equal(dec("-0.01")) {
		t.Errorf("the pair's next payment is %+v, want the long leg's alone", got.Next)
	}
	if e := got.Entry; e.Advice != domain.FundingEnterWait || clockPtr(e.WaitUntil) != "1 10:01:00" || clockPtr(e.EnterBefore) != "1 14:00:00" {
		t.Errorf("entry = %+v", e)
	}

	// Some seconds apart is one payment.
	short.NextAt = at("1 10:00:20")
	got = Entry(long, short, now)
	if clock(got.Next.At) != "1 10:00:00" || !got.Next.PaymentPct.Equal(dec("0.02")) || got.Entry.Advice != domain.FundingEnterNow {
		t.Errorf("together: %+v, %+v", got.Next, got.Entry)
	}
}

func TestAPaymentIsAheadUntilAMarginAfterIt(t *testing.T) {
	// The venues state the next one already.
	now := at("1 08:00:30")
	long, short := issuePair(now)
	if e := Entry(long, short, now).Entry; e.Advice != domain.FundingEnterWait || clockPtr(e.WaitUntil) != "1 08:01:00" {
		t.Errorf("30 s after the payment: %+v", e)
	}
	// A receipt that has passed is not collected by an entry now.
	now = at("1 04:00:30")
	long, short = issuePair(now)
	if e := Entry(long, short, now).Entry; e.Advice != domain.FundingEnterWait || !e.SavesPct.Decimal.Equal(dec("0.02")) {
		t.Errorf("30 s after a receipt: %+v", e)
	}
}

func TestADirectionThatPaysGetsNoAdvice(t *testing.T) {
	long, short := issuePair(at("07:50"))
	long.Rate, short.Rate = short.Rate.Neg(), long.Rate.Neg()
	long.IntervalHours, short.IntervalHours = 8, 8
	long.Rate = dec("0.001")
	if e := Entry(long, short, at("07:50")).Entry; e.Advice != domain.FundingEntryPays || e.WaitUntil != nil {
		t.Errorf("entry = %+v", e)
	}
}

func TestWhatIsNotKnownGivesNoAdvice(t *testing.T) {
	now := at("07:50")
	for name, tc := range map[string]struct {
		change func(*Leg)
		want   domain.FundingTimingUnknown
	}{
		"no rate":              {func(l *Leg) { *l = Leg{} }, domain.FundingTimingNoRate},
		"no interval":          {func(l *Leg) { l.IntervalHours = 0 }, domain.FundingTimingNoInterval},
		"no time":              {func(l *Leg) { l.NextAt = time.Time{} }, domain.FundingTimingNoTime},
		"a time long past":     {func(l *Leg) { l.NextAt = now.Add(-9 * time.Hour) }, domain.FundingTimingNoTime},
		"a time just past":     {func(l *Leg) { l.NextAt = now.Add(-10 * time.Minute) }, ""},
		"a time not caught up": {func(l *Leg) { l.NextAt = now }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			long, short := issuePair(now)
			tc.change(&long)
			entry, exit := Entry(long, short, now), Exit(long, short, Costs{}, now)
			if entry.Unknown != tc.want || exit.Unknown != tc.want {
				t.Fatalf("unknown = %q and %q, want %q", entry.Unknown, exit.Unknown, tc.want)
			}
			if tc.want == "" {
				return
			}
			if entry.Entry != nil || exit.Exit != nil || entry.Next != nil || entry.LongNext != nil || entry.CycleHours != 0 {
				t.Errorf("advice on an unknown: %+v, %+v", entry, exit)
			}
			// The leg that is known still says when it is paid.
			if entry.ShortNext == nil {
				t.Error("the known leg's next payment is missing")
			}
			if _, due := ChargeSoon(long, short, now); due {
				t.Error("warned of a charge that cannot be told")
			}
		})
	}
}

func costs(fees, book string) Costs {
	return Costs{FeesPct: decimal.NewNullDecimal(dec(fees)), BookPct: decimal.NewNullDecimal(dec(book))}
}

func wantPct(t *testing.T, name string, got decimal.Decimal, want string) {
	t.Helper()
	if !got.Equal(dec(want)) {
		t.Errorf("%s = %s, want %s", name, got, want)
	}
}

// The example of issue #366, seen from the entry at 08:01, when all it counts is
// still ahead: +0.14 closed, +0.20 held, +0.28 less a round trip reopened.
func TestExitOfTheIssuesExample(t *testing.T) {
	now := at("08:01")
	long, short := issuePair(now)
	got := Exit(long, short, costs("0.21", "0.01"), now)
	x := got.Exit
	if x == nil || got.Entry != nil {
		t.Fatalf("timing = %+v", got)
	}
	if clock(x.Charge.At) != "1 16:00:00" || clock(x.CloseBefore) != "1 15:59:00" || clockPtr(x.MadeUpAt) != "1 20:00:00" ||
		clock(x.LowestAt) != "1 16:00:00" || clock(x.ReopenFrom) != "1 16:01:00" || clock(x.CompareUntil) != "1 23:59:00" {
		t.Errorf("times: %+v, made up %s", x, clockPtr(x.MadeUpAt))
	}
	wantPct(t, "charge", x.Charge.PaymentPct, "-0.08")
	wantPct(t, "lowest", x.LowestPct, "-0.08")
	wantPct(t, "close", x.ClosePct, "0.14")
	wantPct(t, "hold", x.HoldPct, "0.20")
	wantPct(t, "cost", x.ReopenCostPct.Decimal, "0.22")
	wantPct(t, "reopen", x.ReopenPct.Decimal, "0.06") // 0.28 less 0.22

	// At 15:50 the 0.14 is received and in none of the three.
	now = at("15:50")
	long, short = issuePair(now)
	x = Exit(long, short, costs("0.21", "0.01"), now).Exit
	wantPct(t, "close at 15:50", x.ClosePct, "0")
	wantPct(t, "hold at 15:50", x.HoldPct, "0.06")
	wantPct(t, "reopen at 15:50", x.ReopenPct.Decimal, "-0.08")
}

func TestAChargeLargerThanTheRoundTripIsWorthClosingFor(t *testing.T) {
	now := at("15:50")
	// 0.40 % received every hour, 3 % paid every 8 h; the net charge is 2.6 %.
	long, short := leg("0.03", 8, at("16:00")), leg("0.004", 1, at("16:00"))
	x := Exit(long, short, costs("0.2", "0.05"), now).Exit
	wantPct(t, "charge", x.Charge.PaymentPct, "-2.6")
	wantPct(t, "hold", x.HoldPct, "0.2")
	wantPct(t, "reopen", x.ReopenPct.Decimal, "2.55")
	if !x.ReopenPct.Decimal.GreaterThan(x.HoldPct) || !x.HoldPct.GreaterThan(x.ClosePct) {
		t.Errorf("reopen %s, hold %s, close %s", x.ReopenPct.Decimal, x.HoldPct, x.ClosePct)
	}
}

func TestAChargeThatIsNeverMadeUpFor(t *testing.T) {
	now := at("15:50")
	long, short := leg("0.0020", 8, at("16:00")), leg("0.0002", 1, at("16:00"))
	x := Exit(long, short, Costs{}, now).Exit
	if x.MadeUpAt != nil {
		t.Errorf("made up for at %s", clockPtr(x.MadeUpAt))
	}
	wantPct(t, "hold", x.HoldPct, "-0.04")
	// With nothing known of the cost, the third choice is not priced.
	if x.ReopenPct.Valid || x.ReopenCostPct.Valid {
		t.Errorf("reopen %v at a cost of %v, want both null", x.ReopenPct, x.ReopenCostPct)
	}
	if x := Exit(long, short, Costs{FeesPct: decimal.NewNullDecimal(dec("0.2"))}, now).Exit; x.ReopenPct.Valid || !x.RoundTripFeesPct.Valid {
		t.Errorf("with the fees alone: %+v", x)
	}
}

func TestAPositionInTheDirectionThatNowPays(t *testing.T) {
	now := at("12:00")
	// Both paid every 8 h, and the direction held pays 0.03 % each time.
	long, short := leg("0.0004", 8, at("16:00")), leg("0.0001", 8, at("16:00"))
	got := Exit(long, short, costs("0.2", "0.01"), now)
	x := got.Exit
	if clock(x.Charge.At) != "1 16:00:00" || x.MadeUpAt != nil {
		t.Errorf("exit = %+v", x)
	}
	wantPct(t, "close", x.ClosePct, "0")
	wantPct(t, "hold", x.HoldPct, "-0.03")
	wantPct(t, "reopen", x.ReopenPct.Decimal, "-0.21")
}

func TestARunOfChargesBeforeALargeReceipt(t *testing.T) {
	// 0.02 % paid every hour, 0.40 % received at 16:00.
	now := at("08:30")
	long, short := leg("0.0002", 1, at("09:00")), leg("0.004", 8, at("16:00"))
	x := Exit(long, short, costs("0.05", "0.01"), now).Exit
	if clock(x.Charge.At) != "1 09:00:00" || clock(x.LowestAt) != "1 15:00:00" || clockPtr(x.MadeUpAt) != "1 16:00:00" ||
		clock(x.ReopenFrom) != "1 15:01:00" {
		t.Errorf("exit = %+v, made up %s", x, clockPtr(x.MadeUpAt))
	}
	wantPct(t, "lowest", x.LowestPct, "-0.14")
	wantPct(t, "hold", x.HoldPct, "0.24")
	wantPct(t, "reopen", x.ReopenPct.Decimal, "0.32")
}

func TestNoNetChargeAhead(t *testing.T) {
	now := at("12:00")
	got := Exit(leg("0.0001", 8, at("16:00")), leg("0.0003", 8, at("16:00")), Costs{}, now)
	if got.Exit != nil || got.Unknown != "" || got.Next == nil {
		t.Errorf("timing = %+v", got)
	}
}

func TestPaymentsInMoneyAreOfEachLegsOwnNotional(t *testing.T) {
	now := at("15:50")
	long, short := issuePair(now)
	long.Notional, short.Notional = dec("1000"), dec("1010")
	got := Exit(long, short, Costs{}, now)
	wantPct(t, "long", got.LongNext.PaymentUSD.Decimal, "-1")
	wantPct(t, "short", got.ShortNext.PaymentUSD.Decimal, "0.202")
	wantPct(t, "both", got.Exit.Charge.PaymentUSD.Decimal, "-0.798")

	short.Notional = decimal.Zero
	if got := Exit(long, short, Costs{}, now); got.Exit.Charge.PaymentUSD.Valid || got.ShortNext.PaymentUSD.Valid {
		t.Errorf("an unknown notional gives %+v", got.Exit.Charge)
	}
}

func TestChargeSoon(t *testing.T) {
	for now, want := range map[string]string{
		"07:50": "1 08:00:00", // due in 10 minutes
		"06:50": "1 08:00:00", // what comes at 07:00 does not cover it
		"05:50": "",           // more than two hours off
		"08:01": "",
	} {
		long, short := issuePair(at(now))
		charge, due := ChargeSoon(long, short, at(now))
		if due != (want != "") || (due && clock(charge.At) != want) {
			t.Errorf("at %s: %+v, %v", now, charge, due)
		}
	}
	// A receipt that covers it.
	if charge, due := ChargeSoon(leg("0.0001", 1, at("10:00")), leg("0.003", 8, at("09:30")), at("09:05")); due {
		t.Errorf("a covered charge is warned of: %+v", charge)
	}
}
