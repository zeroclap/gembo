// Package fundingtiming says when a funding pair is worth entering and leaving,
// from the times its two legs are really paid (issue #366). It reads nothing
// itself.
//
// The legs can be paid at different intervals, and then an average says nothing
// of the next hours: a pair that earns 0.02 % an hour and pays 0.10 % every
// eight is ahead over a day and behind for four hours after each large payment.
// Everything here is one walk over the payments ahead, each at its own time,
// for the cycle after which they repeat (the least common multiple of the two
// intervals). Payments within a minute of each other are one.
//
// Entering: the lowest point of the running total, when it is below zero, is
// what waiting avoids, and its time is when to enter. Leaving: the next payment
// that is a net charge, when the ones after it have made up for it, and what
// closing before it, holding through it, and closing and opening again come to
// one cycle after it.
//
// What the figures are not: a forecast. They take today's rates and intervals to
// hold, and say nothing of the price, of an opportunity that is gone after the
// wait, or of a reopening that fails. A venue may charge an order that fills
// within seconds of a payment, so "after" is Margin later and "before" is Margin
// sooner, and for that long after a payment a charge is still counted as ahead
// while a receipt is not. A time or an interval that is not known gives no advice.
package fundingtiming

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// Margin is kept clear of a payment, on either side.
	Margin = time.Minute
	// Soon is how far ahead a charge is warned of before an open.
	Soon = 2 * time.Hour

	together = time.Minute // payments this close are one
)

var hundred = decimal.NewFromInt(100)

// Leg is one side of a pair as its venue states it.
type Leg struct {
	Known         bool            // that there is a rate at all
	Rate          decimal.Decimal // a fraction; positive: longs pay shorts
	IntervalHours int
	NextAt        time.Time
	Notional      decimal.Decimal // of what a position holds; zero when there is none
}

// LegOf is the leg of an opportunity.
func LegOf(l domain.ArbitrageLeg) Leg {
	return Leg{Known: true, Rate: l.FundingRate, IntervalHours: l.IntervalHours, NextAt: l.NextFundingAt}
}

// LegOfRate is a leg by its contract's funding rate, nil when there is none that
// can be used.
func LegOfRate(r *domain.FundingRate) Leg {
	if r == nil {
		return Leg{}
	}
	return Leg{Known: true, Rate: r.Rate, IntervalHours: r.IntervalHours, NextAt: r.NextFundingTime}
}

func (l Leg) interval() time.Duration { return time.Duration(l.IntervalHours) * time.Hour }

func (l Leg) unknown(now time.Time) domain.FundingTimingUnknown {
	switch {
	case !l.Known:
		return domain.FundingTimingNoRate
	case l.IntervalHours <= 0:
		return domain.FundingTimingNoInterval
	case l.NextAt.IsZero(), l.NextAt.Before(now.Add(-l.interval())):
		return domain.FundingTimingNoTime
	}
	return ""
}

// firstAfter is the leg's first payment later than t, by its schedule.
func (l Leg) firstAfter(t time.Time) time.Time {
	step := l.interval()
	at := l.NextAt
	for at.After(t) {
		at = at.Add(-step)
	}
	for !at.After(t) {
		at = at.Add(step)
	}
	return at
}

// event is one time at which a leg or both are paid.
type event struct {
	first, last time.Time // the same, or the two legs' times when both are paid
	pct         decimal.Decimal
	usd         decimal.NullDecimal
}

func (e event) due() domain.FundingDue {
	return domain.FundingDue{At: e.first, PaymentPct: e.pct, PaymentUSD: e.usd}
}

// pair is both legs, each known.
type pair struct {
	long, short Leg
	cycle       time.Duration
}

// payment is what one leg pays the holder.
func payment(l Leg, isLong bool, at time.Time) event {
	rate := l.Rate
	if isLong {
		rate = rate.Neg()
	}
	e := event{first: at, last: at, pct: rate.Mul(hundred)}
	if l.Notional.IsPositive() {
		e.usd = decimal.NewNullDecimal(rate.Mul(l.Notional))
	}
	return e
}

// events are the payments in (from, until], in order.
func (p pair) events(from, until time.Time) []event {
	var all []event
	for _, side := range []struct {
		leg    Leg
		isLong bool
	}{{p.long, true}, {p.short, false}} {
		for at := side.leg.firstAfter(from); !at.After(until); at = at.Add(side.leg.interval()) {
			all = append(all, payment(side.leg, side.isLong, at))
		}
	}
	slices.SortStableFunc(all, func(a, b event) int { return a.first.Compare(b.first) })

	merged := all[:0]
	for _, e := range all {
		if n := len(merged); n > 0 && e.first.Sub(merged[n-1].first) <= together {
			m := &merged[n-1]
			m.last, m.pct = e.first, m.pct.Add(e.pct)
			if m.usd.Valid && e.usd.Valid {
				m.usd.Decimal = m.usd.Decimal.Add(e.usd.Decimal)
			} else {
				m.usd = decimal.NullDecimal{}
			}
			continue
		}
		merged = append(merged, e)
	}
	return merged
}

// aheadOfEntry are the payments up to until that an order sent now can still
// meet: those that are ahead, and a charge of the last Margin.
func (p pair) aheadOfEntry(now, until time.Time) []event {
	return slices.DeleteFunc(p.events(now.Add(-Margin), until), func(e event) bool {
		return !e.last.After(now) && !e.pct.IsNegative()
	})
}

func total(events []event) decimal.Decimal {
	sum := decimal.Zero
	for _, e := range events {
		sum = sum.Add(e.pct)
	}
	return sum
}

// lowest is the index of the first of events at which their running total is
// least, and that total.
func lowest(events []event) (int, decimal.Decimal) {
	at, least, running := 0, decimal.Zero, decimal.Zero
	for i, e := range events {
		running = running.Add(e.pct)
		if i == 0 || running.LessThan(least) {
			at, least = i, running
		}
	}
	return at, least
}

// schedule is the part that entering and leaving share: the next payment of each
// leg and of the pair. ok is false when a leg is not known, which the timing
// then says.
func schedule(long, short Leg, now time.Time) (t domain.FundingTiming, p pair, ok bool) {
	next := func(l Leg, isLong bool) *domain.FundingDue {
		if why := l.unknown(now); why != "" {
			if t.Unknown == "" {
				t.Unknown = why
			}
			return nil
		}
		due := payment(l, isLong, l.firstAfter(now)).due()
		return &due
	}
	t.LongNext, t.ShortNext = next(long, true), next(short, false)
	if t.Unknown != "" {
		return t, pair{}, false
	}
	t.CycleHours = lcm(long.IntervalHours, short.IntervalHours)
	p = pair{long: long, short: short, cycle: time.Duration(t.CycleHours) * time.Hour}
	due := p.events(now, now.Add(p.cycle+together))[0].due()
	t.Next = &due
	return t, p, true
}

// Entry is the timing of a pair that is not entered yet.
func Entry(long, short Leg, now time.Time) domain.FundingTiming {
	t, p, ok := schedule(long, short, now)
	if !ok {
		return t
	}
	if total(p.events(now, now.Add(p.cycle))).IsNegative() {
		t.Entry = &domain.FundingEntry{Advice: domain.FundingEntryPays}
		return t
	}
	events := p.aheadOfEntry(now, now.Add(p.cycle))
	i, least := lowest(events)
	if !least.IsNegative() {
		t.Entry = &domain.FundingEntry{Advice: domain.FundingEnterNow}
		return t
	}
	after := events[i].last
	until := after.Add(Margin)
	before := p.events(after, after.Add(p.cycle))[0].first
	t.Entry = &domain.FundingEntry{
		Advice:         domain.FundingEnterWait,
		AfterPaymentAt: &after,
		WaitUntil:      &until,
		EnterBefore:    &before,
		SavesPct:       decimal.NewNullDecimal(least.Neg()),
	}
	return t
}

// ChargeSoon is the first charge due within Soon that the payments before it do
// not cover, for a position entered now.
func ChargeSoon(long, short Leg, now time.Time) (domain.FundingDue, bool) {
	if long.unknown(now) != "" || short.unknown(now) != "" {
		return domain.FundingDue{}, false
	}
	running := decimal.Zero
	for _, e := range (pair{long: long, short: short}).aheadOfEntry(now, now.Add(Soon)) {
		if running = running.Add(e.pct); running.IsNegative() {
			return e.due(), true
		}
	}
	return domain.FundingDue{}, false
}

// Costs is what closing a pair and opening it again costs now, in percent, each
// null when it is not known.
type Costs struct {
	FeesPct decimal.NullDecimal
	BookPct decimal.NullDecimal
}

// Exit is the timing of a pair that is held in this direction.
func Exit(long, short Leg, costs Costs, now time.Time) domain.FundingTiming {
	t, p, ok := schedule(long, short, now)
	if !ok {
		return t
	}
	// The charge is in the coming cycle, and what follows it takes one more.
	events := p.events(now, now.Add(2*p.cycle))
	c := slices.IndexFunc(events, func(e event) bool { return e.pct.IsNegative() })
	if c < 0 || events[c].first.After(now.Add(p.cycle)) {
		return t
	}
	charge := events[c]
	// One cycle from the charge, up to and without the same charge again.
	end := charge.first.Add(p.cycle)
	since := events[c:]
	if i := slices.IndexFunc(since, func(e event) bool { return !e.first.Before(end) }); i >= 0 {
		since = since[:i]
	}

	x := &domain.FundingExit{
		Charge:           charge.due(),
		CloseBefore:      charge.first.Add(-Margin),
		CompareUntil:     end.Add(-Margin),
		ClosePct:         total(events[:c]),
		RoundTripFeesPct: costs.FeesPct,
		BookCostPct:      costs.BookPct,
	}
	x.HoldPct = x.ClosePct.Add(total(since))

	// The run of payments up to the one that makes up for the charge.
	run, running := since, decimal.Zero
	for i, e := range since {
		if running = running.Add(e.pct); !running.IsNegative() {
			at := e.last
			x.MadeUpAt, run = &at, since[:i+1]
			break
		}
	}
	low, least := lowest(run)
	x.LowestAt, x.LowestPct = run[low].last, least
	x.ReopenFrom = x.LowestAt.Add(Margin)

	if costs.FeesPct.Valid && costs.BookPct.Valid {
		cost := costs.FeesPct.Decimal.Add(costs.BookPct.Decimal)
		x.ReopenCostPct = decimal.NewNullDecimal(cost)
		x.ReopenPct = decimal.NewNullDecimal(x.ClosePct.Add(total(since[low+1:])).Sub(cost))
	}
	t.Exit = x
	return t
}

// lcm is the least common multiple of two positive numbers.
func lcm(a, b int) int {
	x, y := a, b
	for y != 0 {
		x, y = y, x%y
	}
	return a / x * b
}
