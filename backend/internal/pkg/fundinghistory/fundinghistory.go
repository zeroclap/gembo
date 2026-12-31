// Package fundinghistory says what a funding pair has actually paid, from the
// settlements market-data-collector stores (issue #170). It reads nothing
// itself.
//
// A pair is long one contract and short another, and what it paid is the short
// leg's settlements less the long leg's. The payments made are added up, never
// a rate normalised to 8 h, so legs with different intervals, and an interval
// that changes, need nothing else.
//
// A window W is (end - W, end]: a settlement on its start is not in it. end is
// now, except when a settlement that was due less than Grace ago is not stored
// yet: end is then just before its funding time, so that the sum is whole over
// a window that ends a few minutes ago, and not one payment short of one that
// ends now.
//
// A window is complete only when the stored history of both legs covers it.
// Otherwise its values are null and it names each leg that does not, and why:
//   - not_yet_backfilled: the leg has not been read, or not far enough back, or
//     a settlement that was due Grace ago or earlier has not been read;
//   - listed_after_window_start: the venue listed the contract inside it;
//   - no_history: the venue has no settlement for the contract;
//   - gap: two settlements are further apart than the longest interval, which
//     is 8 h, or the contract's own if that is longer.
//
// Nothing is estimated, and a partial sum is never shown as a whole one.
//
// The 8-hour buckets are the UTC ones that end at 00:00, 08:00 and 16:00, whole
// ones only: the latest ends at or before end. A settlement on the boundary
// belongs to the bucket that ends there.
//
// What the numbers are not: funding paid is not money earned. Price and basis
// moves and fees are not in them, and what was paid is no forecast.
package fundinghistory

import (
	"slices"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// Grace is how long after a funding time its settlement may still be on its
	// way: the venue publishes it and market-data-collector reads it.
	Grace = 15 * time.Minute

	maxInterval = 8 * time.Hour // the longest of the venues paired
	slack       = time.Minute   // between a funding time and the time of its settlement

	bucket     = 8 * time.Hour
	buckets24h = 3
	buckets7d  = 21

	day = 24 * time.Hour

	recentPayments = 8 // a whole cycle of a leg paid hourly beside one paid every 8 h
)

var (
	hundred      = decimal.NewFromInt(100)
	hoursPerYear = decimal.NewFromInt(365 * 24)
)

// Leg is one side of a pair.
type Leg struct {
	ExchangeID string
	Stored     domain.ContractFundingHistory // zero: nothing is stored
	// NextFundingAt and IntervalHours are the live rate's; zero if unknown.
	NextFundingAt time.Time
	IntervalHours int
}

// LegOf is the leg of an opportunity with what is stored of its contract.
func LegOf(leg domain.ArbitrageLeg, stored domain.ContractFundingHistory) Leg {
	return Leg{
		ExchangeID:    leg.ExchangeID,
		Stored:        stored,
		NextFundingAt: leg.NextFundingAt,
		IntervalHours: leg.IntervalHours,
	}
}

// Paid is what the pair of long and short has paid as of now. CurrentVsPaid7d
// is left null: it needs the current APR, see CurrentVsPaid.
//
// With the same legs the answer changes only at a whole hour, when a payment
// leaves a window, a bucket ends or a settlement falls due, or Grace after one.
func Paid(long, short Leg, now time.Time) domain.FundingPaid {
	end := windowEnd(now, long, short)
	out := domain.FundingPaid{
		AsOf: domain.FundingAsOf{Long: lastIncluded(long, end), Short: lastIncluded(short, end)},
	}

	for _, w := range []struct {
		span     time.Duration
		pct, apr *decimal.NullDecimal
		window   *domain.FundingWindow
	}{
		{day, &out.PaidPct24h, &out.PaidAPR24h, &out.Window24h},
		{3 * day, &out.PaidPct3d, &out.PaidAPR3d, &out.Window3d},
		{7 * day, &out.PaidPct7d, &out.PaidAPR7d, &out.Window7d},
	} {
		start := end.Add(-w.span)
		*w.window = window(long, short, start, end, now)
		if !w.window.Complete {
			continue
		}
		pct := sum(short, start, end).Sub(sum(long, start, end)).Mul(hundred)
		*w.pct = valid(pct)
		*w.apr = valid(pct.Mul(hoursPerYear).Div(decimal.NewFromInt(int64(w.span / time.Hour))))
	}

	last := end.Truncate(bucket)
	if window(long, short, last.Add(-buckets7d*bucket), end, now).Complete {
		against, n := 0, buckets7d
		for _, net := range netByBucket(long, short, last, buckets7d) {
			if net.IsNegative() {
				against++
			}
		}
		out.AgainstBuckets7d, out.Buckets7d = &against, &n
	}
	if out.Window7d.Complete {
		start := end.Add(-7 * day)
		changed := intervalChanged(long, start, end) || intervalChanged(short, start, end)
		out.IntervalChanged7d = &changed
	}
	return out
}

// CurrentVsPaid is apr over what the pair paid a year over the last 7 days: far
// above 1 is a rate the pair has not paid lately.
func CurrentVsPaid(apr decimal.Decimal, paidAPR7d decimal.NullDecimal) decimal.NullDecimal {
	if !paidAPR7d.Valid || paidAPR7d.Decimal.IsZero() {
		return decimal.NullDecimal{}
	}
	return valid(apr.Div(paidAPR7d.Decimal))
}

// Range24h is the least, the most and the mean the pair paid in a whole 8-hour
// bucket, over the latest three, beside the net rate it has now. All are
// fractions of the notional.
func Range24h(long, short Leg, currentRate8h decimal.Decimal, now time.Time) domain.FundingRange24h {
	end := windowEnd(now, long, short)
	last := end.Truncate(bucket)
	w := window(long, short, last.Add(-buckets24h*bucket), end, now)
	out := domain.FundingRange24h{CurrentRate8h: currentRate8h, Missing: w.Missing}
	if !w.Complete {
		return out
	}
	net := netByBucket(long, short, last, buckets24h)
	out.MinRate8h = valid(decimal.Min(net[0], net[1:]...))
	out.MaxRate8h = valid(decimal.Max(net[0], net[1:]...))
	out.MeanRate8h = valid(decimal.Avg(net[0], net[1:]...))
	return out
}

// Recent is what the pair paid at each of its latest payments of the last 24
// hours, at most recentPayments of them, the latest first (issue #366). It says
// nothing when the history of either leg does not cover those hours.
func Recent(long, short Leg, now time.Time) domain.FundingRecent {
	end := windowEnd(now, long, short)
	start := end.Add(-day)
	w := window(long, short, start, end, now)
	out := domain.FundingRecent{Payments: []domain.PaidPayment{}, Missing: w.Missing}
	if !w.Complete {
		return out
	}
	for _, s := range between(long, start, end) {
		pct := s.Rate.Neg().Mul(hundred)
		out.Payments = append(out.Payments, domain.PaidPayment{At: s.SettledAt, LongPct: valid(pct), NetPct: pct})
	}
	for _, s := range between(short, start, end) {
		pct := s.Rate.Mul(hundred)
		// The two legs' settlements of one funding time are some seconds apart.
		i := slices.IndexFunc(out.Payments, func(p domain.PaidPayment) bool {
			return !p.ShortPct.Valid && p.At.Sub(s.SettledAt).Abs() <= slack
		})
		if i < 0 {
			out.Payments = append(out.Payments, domain.PaidPayment{At: s.SettledAt, ShortPct: valid(pct), NetPct: pct})
			continue
		}
		p := &out.Payments[i]
		p.ShortPct, p.NetPct = valid(pct), p.NetPct.Add(pct)
	}
	slices.SortStableFunc(out.Payments, func(a, b domain.PaidPayment) int { return b.At.Compare(a.At) })
	if len(out.Payments) > recentPayments {
		out.Payments = out.Payments[:recentPayments]
	}
	return out
}

// windowEnd is now, or just before the first funding time whose settlement is
// not stored but may still be on its way.
func windowEnd(now time.Time, legs ...Leg) time.Time {
	end := now
	for _, l := range legs {
		due := missingSince(l, now)
		if !due.IsZero() && now.Sub(due) < Grace && due.Add(-time.Second).Before(end) {
			end = due.Add(-time.Second)
		}
	}
	return end
}

// missingSince is the first funding time up to now, on the live rate's
// schedule, whose settlement is due and not stored; zero if there is none.
func missingSince(l Leg, now time.Time) time.Time {
	rows := l.Stored.Settlements
	if len(rows) == 0 || l.NextFundingAt.IsZero() || l.IntervalHours <= 0 {
		return time.Time{}
	}
	step := time.Duration(l.IntervalHours) * time.Hour
	after := rows[len(rows)-1].SettledAt.Add(slack)
	// The first funding time of the schedule that is later than after.
	t := l.NextFundingAt.Add(-(l.NextFundingAt.Sub(after) / step) * step)
	if !t.After(after) {
		t = t.Add(step)
	}
	// A venue asked well after a funding time, with no settlement for it, made
	// none: the schedule has changed since.
	for !t.Add(Grace).After(l.Stored.Coverage.Through) {
		t = t.Add(step)
	}
	if t.After(now) {
		return time.Time{}
	}
	return t
}

// window says whether both legs cover (start, end].
func window(long, short Leg, start, end, now time.Time) domain.FundingWindow {
	out := domain.FundingWindow{Missing: []domain.FundingMissing{}}
	for _, side := range []struct {
		leg  Leg
		side domain.PositionSide
	}{{long, domain.PositionSideLong}, {short, domain.PositionSideShort}} {
		if reason := missingReason(side.leg, start, end, now); reason != "" {
			out.Missing = append(out.Missing, domain.FundingMissing{
				ExchangeID: side.leg.ExchangeID, Side: side.side, Reason: reason,
			})
		}
	}
	out.Complete = len(out.Missing) == 0
	return out
}

// missingReason says why the stored history of l does not cover (start, end],
// or "" if it does.
func missingReason(l Leg, start, end, now time.Time) domain.FundingMissingReason {
	c := l.Stored.Coverage
	switch {
	case c.Through.IsZero():
		return domain.FundingNotYetBackfilled
	case c.ListedAt.After(start):
		return domain.FundingListedAfterWindowStart
	case c.From.After(start):
		return domain.FundingNotYetBackfilled
	}
	if due := missingSince(l, now); !due.IsZero() && !due.After(end) {
		return domain.FundingNotYetBackfilled
	}
	rows := l.Stored.Settlements
	if len(rows) == 0 {
		return domain.FundingNoHistory
	}

	// From the last settlement before the window, or else its start, to its
	// end, no two may be further apart than the contract can be.
	spacing := max(maxInterval, time.Duration(l.IntervalHours)*time.Hour)
	first, past := after(rows, start), after(rows, end)
	last := start
	if first > 0 {
		last = rows[first-1].SettledAt
	}
	for _, s := range rows[first:past] {
		if s.SettledAt.Sub(last) > spacing+slack {
			return domain.FundingGap
		}
		last = s.SettledAt
	}
	// The latest one may still be on its way.
	if end.Sub(last) > spacing+Grace {
		return domain.FundingGap
	}
	return ""
}

// after is the index of the first of rows, oldest first, that is later than t.
func after(rows []domain.FundingSettlement, t time.Time) int {
	return sort.Search(len(rows), func(i int) bool { return rows[i].SettledAt.After(t) })
}

// between is the settlements of l in (start, end].
func between(l Leg, start, end time.Time) []domain.FundingSettlement {
	rows := l.Stored.Settlements
	return rows[after(rows, start):after(rows, end)]
}

func sum(l Leg, start, end time.Time) decimal.Decimal {
	total := decimal.Zero
	for _, s := range between(l, start, end) {
		total = total.Add(s.Rate)
	}
	return total
}

// netByBucket is what the pair paid in each of the n whole buckets that end at
// or before last, a bucket boundary; the latest first.
func netByBucket(long, short Leg, last time.Time, n int) []decimal.Decimal {
	net := slices.Repeat([]decimal.Decimal{decimal.Zero}, n)
	start := last.Add(-time.Duration(n) * bucket)
	for _, s := range between(long, start, last) {
		i := int(last.Sub(s.SettledAt) / bucket)
		net[i] = net[i].Sub(s.Rate)
	}
	for _, s := range between(short, start, last) {
		i := int(last.Sub(s.SettledAt) / bucket)
		net[i] = net[i].Add(s.Rate)
	}
	return net
}

// intervalChanged reports whether the times between the settlements of l in
// (start, end], and from the one before them, are not all the same number of
// hours. Under half an hour is no interval: Binance pays the funding of a stock
// dividend about a second after the regular one.
func intervalChanged(l Leg, start, end time.Time) bool {
	rows := l.Stored.Settlements
	first, past := after(rows, start), after(rows, end)
	var interval time.Duration
	for i := max(first, 1); i < past; i++ {
		gap := rows[i].SettledAt.Sub(rows[i-1].SettledAt).Round(time.Hour)
		switch {
		case gap == 0:
		case interval == 0:
			interval = gap
		case gap != interval:
			return true
		}
	}
	return false
}

// lastIncluded is the time of the last settlement of l up to end.
func lastIncluded(l Leg, end time.Time) *time.Time {
	i := after(l.Stored.Settlements, end)
	if i == 0 {
		return nil
	}
	at := l.Stored.Settlements[i-1].SettledAt
	return &at
}

func valid(d decimal.Decimal) decimal.NullDecimal { return decimal.NewNullDecimal(d) }
