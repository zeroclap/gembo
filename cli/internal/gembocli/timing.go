package gembocli

// When a funding pair is worth entering and leaving (issue #366). The API works
// it out of the times the two legs are paid; this only says it in words. A pair
// it gives no advice for is shown as unknown, never as "enter now" or "hold".

import (
	"bytes"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

// signedPct is a percentage the API gives in percent, with its sign.
func signedPct(d decimal.Decimal) string { return signed(d.Round(4)) + "%" }

func dueText(d *FundingDue, now time.Time) string {
	if d == nil {
		return unknown
	}
	usd := ""
	if d.PaymentUSD.Valid {
		usd = " (" + signedAmount(d.PaymentUSD.Decimal) + " USD)"
	}
	return fmt.Sprintf("%s%s %s", signedPct(d.PaymentPct), usd, whenText(d.At, now))
}

// whenText is a time, and how far off it is when the API's time is known.
func whenText(at, now time.Time) string {
	if now.IsZero() {
		return "at " + ts(at)
	}
	return fmt.Sprintf("at %s (%s)", ts(at), relTime(at, now))
}

func timingUnknownText(why FundingTimingUnknown) string {
	switch why {
	case FundingTimingNoRate:
		return "a leg has no fresh funding rate"
	case FundingTimingNoInterval:
		return "a venue does not state how often a leg is paid"
	case FundingTimingNoTime:
		return "a venue does not state when a leg is next paid"
	}
	return clean(string(why))
}

// entryText says when to enter a pair, for its funding alone.
func entryText(t *FundingTiming, now time.Time) string {
	switch {
	case t == nil:
		return noValue
	case t.Unknown != "":
		return "no advice: " + timingUnknownText(t.Unknown)
	case t.Entry == nil:
		return noValue
	}
	e := t.Entry
	switch {
	case e.Advice == FundingEnterNow:
		return "now: no payment ahead leaves it below where it began"
	case e.Advice == FundingEntryPays:
		return "no advice: this direction pays over a whole cycle"
	case e.Advice == FundingEnterWait && e.WaitUntil != nil && e.EnterBefore != nil && e.SavesPct.Valid:
		return fmt.Sprintf("wait until %s: saves %s, if you enter before the next payment at %s",
			whenText(*e.WaitUntil, now)[len("at "):], pct(e.SavesPct.Decimal), ts(*e.EnterBefore))
	}
	return clean(string(e.Advice))
}

// entryShort is entryText in a column.
func entryShort(t *FundingTiming) string {
	if t == nil || t.Unknown != "" || t.Entry == nil {
		return noValue
	}
	e := t.Entry
	if e.Advice == FundingEnterWait && e.WaitUntil != nil && e.SavesPct.Valid {
		return fmt.Sprintf("%s saves %s", ts(*e.WaitUntil), pct(e.SavesPct.Decimal))
	}
	return clean(string(e.Advice))
}

// legsNextText is the next payment of each leg, each at its own time.
func legsNextText(t *FundingTiming, now time.Time) string {
	return fmt.Sprintf("long %s, short %s", dueText(t.LongNext, now), dueText(t.ShortNext, now))
}

// renderLeaving says what an open position is paid next and what its next net
// charge means for leaving it.
func renderLeaving(out *bytes.Buffer, t *FundingTiming, now time.Time) {
	if t == nil {
		return
	}
	fmt.Fprintf(out, "  next funding  %s\n", legsNextText(t, now))
	if t.Unknown != "" {
		fmt.Fprintf(out, "  leaving     no advice: %s\n", timingUnknownText(t.Unknown))
		return
	}
	x := t.Exit
	if x == nil {
		fmt.Fprintf(out, "  leaving     no net charge in the next %dh at today's rates\n", t.CycleHours)
		return
	}
	made := fmt.Sprintf("not made up for within the %dh cycle", t.CycleHours)
	if x.MadeUpAt != nil {
		made = "made up for by " + ts(*x.MadeUpAt)
	}
	fmt.Fprintf(out, "  net charge  %s, %s\n", dueText(&x.Charge, now), made)
	if !x.LowestAt.Equal(x.Charge.At) {
		fmt.Fprintf(out, "              with the payments after it down to %s by %s\n", signedPct(x.LowestPct), ts(x.LowestAt))
	}
	fmt.Fprintf(out, "  leaving     funding from now to %s at today's rates, what was received before not counted:\n", ts(x.CompareUntil))
	fmt.Fprintf(out, "                close for good before %s: %s\n", ts(x.CloseBefore), signedPct(x.ClosePct))
	fmt.Fprintf(out, "                hold: %s\n", signedPct(x.HoldPct))
	if x.ReopenPct.Valid && x.ReopenCostPct.Valid {
		fmt.Fprintf(out, "                close, and reopen from %s: %s, after a second round trip of %s (fees %s, books %s as they are now)\n",
			ts(x.ReopenFrom), signedPct(x.ReopenPct.Decimal), pct(x.ReopenCostPct.Decimal), pctOrUnknown(x.RoundTripFeesPct), pctOrUnknown(x.BookCostPct))
	} else {
		fmt.Fprintf(out, "                close, and reopen from %s: %s, the cost of a second round trip is not known (fees %s, books %s)\n",
			ts(x.ReopenFrom), unknown, pctOrUnknown(x.RoundTripFeesPct), pctOrUnknown(x.BookCostPct))
	}
	fmt.Fprintln(out, "              Rates change, and a reopening can fail or find a worse spread. Nothing closes by itself.")
}

// renderRecent lists what the pair really paid at its latest payments, beside
// what is predicted.
func renderRecent(out *bytes.Buffer, r *FundingRecent) {
	if r == nil {
		return
	}
	if len(r.Payments) == 0 {
		why := "nothing in the last 24h"
		if len(r.Missing) > 0 {
			why = missingText(r.Missing)
		}
		fmt.Fprintf(out, "  paid lately  %s: %s\n", noValue, why)
		return
	}
	fmt.Fprintln(out, "  paid lately  what the two contracts really paid, the latest first:")
	leg := func(d decimal.NullDecimal) string {
		if !d.Valid {
			return "not due"
		}
		return signedPct(d.Decimal)
	}
	tw := newTable(out)
	tw.row("    TIME\tLONG\tSHORT\tNET")
	for _, p := range r.Payments {
		tw.row("    %s\t%s\t%s\t%s", ts(p.At), leg(p.LongPct), leg(p.ShortPct), signedPct(p.NetPct))
	}
	tw.flush()
}
