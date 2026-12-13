package gembocli

// What a funding pair has actually paid (issue #171), beside the current APR,
// which is one rate extrapolated over a year. The API computes it; this filters,
// sorts and prints. A window the stored history does not cover is null there and
// is shown as a dash here: it is never read as zero.

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// noValue stands for a value over a window that is not complete.
const noValue = "—"

// warnAbovePaid is how many times what the pair paid over 7 days the current APR
// may be before a simulation warns that it assumes a rate not paid lately.
var warnAbovePaid = decimal.NewFromInt(3)

// paidAPRs are what the pair paid over 24 hours and over 7 days, as a year's
// rate; neither is valid without a history.
func paidAPRs(h *FundingPaid) (day, week decimal.NullDecimal) {
	if h == nil {
		return day, week
	}
	return h.PaidAPR24h, h.PaidAPR7d
}

// against7d is how many of the whole 8-hour periods of the last 7 days the pair
// paid the wrong way in, and of how many.
func against7d(h *FundingPaid) (against, of int, known bool) {
	if h == nil || h.AgainstBuckets7d == nil || h.Buckets7d == nil {
		return 0, 0, false
	}
	return *h.AgainstBuckets7d, *h.Buckets7d, true
}

// keepPaid applies the filters on what a pair paid. A row without the value a
// filter asks about fails it.
func (f opportunityFilter) keepPaid(h *FundingPaid) bool {
	if f.completeOnly && (h == nil || !h.Window7d.Complete) {
		return false
	}
	if f.minPaidAPR7d != nil {
		if _, week := paidAPRs(h); !week.Valid || week.Decimal.LessThan(*f.minPaidAPR7d) {
			return false
		}
	}
	if f.maxAgainst7d != nil {
		if against, _, known := against7d(h); !known || against > *f.maxAgainst7d {
			return false
		}
	}
	return true
}

// morePaidFirst orders funding rows by what they paid over 7 days, the most
// first. A row that does not know comes after every row that does.
func morePaidFirst(a, b opportunityRow) int {
	var x, y decimal.NullDecimal
	if a.arb.Funding != nil {
		_, x = paidAPRs(a.arb.Funding.History)
	}
	if b.arb.Funding != nil {
		_, y = paidAPRs(b.arb.Funding.History)
	}
	switch {
	case x.Valid && y.Valid:
		return y.Decimal.Cmp(x.Decimal)
	case x.Valid:
		return -1
	case y.Valid:
		return 1
	}
	return 0
}

func paidText(d decimal.NullDecimal) string {
	if !d.Valid {
		return noValue
	}
	return pct(d.Decimal)
}

func againstText(h *FundingPaid) string {
	against, of, known := against7d(h)
	if !known {
		return noValue
	}
	return fmt.Sprintf("%d/%d", against, of)
}

// missingText says in words which legs' history does not cover a window.
func missingText(missing []FundingMissing) string {
	legs := make([]string, len(missing))
	for i, m := range missing {
		var why string
		switch m.Reason {
		case FundingNoHistory:
			why = "has no funding history at the venue"
		case FundingListedAfterWindowStart:
			why = "was listed too recently"
		case FundingGap:
			why = "has a gap in its history"
		case FundingNotYetBackfilled:
			why = "has not been read far enough yet"
		default:
			why = clean(string(m.Reason))
		}
		legs[i] = fmt.Sprintf("%s (%s) %s", clean(m.ExchangeID), clean(m.Side), why)
	}
	return strings.Join(legs, ", ")
}

// renderPaid says what the pair has actually paid, beside a projection that
// assumes today's rates.
func renderPaid(out *bytes.Buffer, f *FundingArbitrage, r FundingRange24h) {
	h := f.History
	if h == nil {
		fmt.Fprintf(out, "  paid         %s: the API has no history for this pair\n", noValue)
	} else {
		day, week := paidAPRs(h)
		fmt.Fprintf(out, "  paid         24h %s, 7d %s (APR; current APR %s); against 7d %s\n",
			paidText(day), paidText(week), pct(f.APR), againstText(h))
		for _, w := range []struct {
			name   string
			window FundingWindow
		}{{"24h", h.Window24h}, {"7d", h.Window7d}} {
			if !w.window.Complete && len(w.window.Missing) > 0 {
				fmt.Fprintf(out, "               %s is not known: %s\n", w.name, missingText(w.window.Missing))
			}
		}
	}
	switch {
	case r.MinRate8h.Valid && r.MaxRate8h.Valid && r.MeanRate8h.Valid:
		// A mean has the digits of a division, so all four are rounded.
		percent := func(d decimal.Decimal) string { return pct(d.Mul(decimal.NewFromInt(100))) }
		fmt.Fprintf(out, "  paid per 8h  %s to %s, mean %s, over the last 24h; net rate now %s\n",
			percent(r.MinRate8h.Decimal), percent(r.MaxRate8h.Decimal), percent(r.MeanRate8h.Decimal), percent(r.CurrentRate8h))
	case len(r.Missing) > 0:
		fmt.Fprintf(out, "  paid per 8h  %s: %s\n", noValue, missingText(r.Missing))
	default:
		fmt.Fprintf(out, "  paid per 8h  %s\n", noValue)
	}
}

// paidWarning is why a projection at today's rates should not be taken at its
// word, or "" when what was paid does not say so, or is not known.
func paidWarning(f *FundingArbitrage) string {
	_, week := paidAPRs(f.History)
	if !week.Valid || !f.APR.IsPositive() {
		return ""
	}
	var paid string
	switch ratio := f.History.CurrentVsPaid7d; {
	// The ratio says nothing of a pair that paid nothing or the wrong way.
	case !week.Decimal.IsPositive():
		paid = fmt.Sprintf("it paid %s APR, nothing or the wrong way", pct(week.Decimal))
	case ratio.Valid && ratio.Decimal.GreaterThan(warnAbovePaid):
		paid = fmt.Sprintf("the current APR is %s times the %s APR it paid", ratio.Decimal.Round(1), pct(week.Decimal))
	default:
		return ""
	}
	return fmt.Sprintf("Warning: the projection assumes a rate the pair has not paid recently: over the last 7 days %s.", paid)
}
