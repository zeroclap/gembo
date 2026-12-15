package pnl

import (
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// The statistics of a summary that are not sums of entries (issue #208): the
// entry slippage of each venue, the entry spread, and how long positions were
// held. They read only what is stored, the P&L reports and the positions, and the
// rules are those of the package:
//
//   - Nothing is estimated. A position counts in them only when its P&L is
//     complete and what they compare is stored: the offer's quotes and spread,
//     and the base quantity each leg opened with. Any other position that falls
//     in their days is named, with the reason, and is in no figure.
//   - A position is placed in a day by when it opened, for the entry figures, and
//     by when it closed, for the hold time. One that cannot be placed is always
//     named.
//   - Slippage is the mean of each leg's, weighted by what the offer's quote of
//     the leg was worth: the base quantity the leg opened with times the quoted
//     price. That is the cost of the fills against the quotes over the value of
//     the quotes. Base quantities alone are not comparable between symbols, and
//     would weigh a cheap symbol by its price rather than by what was traded.
//     The weights are in each position's settle currency, which for what Gembo
//     trades is a dollar stablecoin.

// basisPoints is how many of them make 1: a ratio times this is in basis points.
var basisPoints = decimal.NewFromInt(10000)

// Why a position is left out of a statistic.
const (
	leftNeverOpened = "the position never finished opening, so its entry has no day"
	leftNoOpening   = "the position has no opening time, so its hold time is not known"
	leftNoClosing   = "the position is closed with no closing time, so its hold time is not known"
	leftBackwards   = "the position closed before it opened, so its hold time is not known"
	leftIncomplete  = "its P&L is incomplete (gembo pnl show says what)"
	leftNoBaseQty   = "its stored P&L is from before base quantities were kept (gembo pnl recompute stores it again)"
	leftNoQuote     = "its stored P&L holds no quote to weigh the slippage by"
	leftNoOffer     = "nothing to compare the fills with: "
)

// utcDay is the UTC day of a time, as the summary is keyed and filtered.
func utcDay(t time.Time) string { return t.UTC().Format(dayLayout) }

// inDays reports whether a UTC day is within from and to, either of which may be
// empty for unbounded.
func inDays(d, from, to string) bool {
	return (from == "" || d >= from) && (to == "" || d <= to)
}

func leftOut(list []domain.PnLLeftOut, id, reason string) []domain.PnLLeftOut {
	return append(list, domain.PnLLeftOut{PositionID: id, Reason: reason})
}

func sortLeftOut(list []domain.PnLLeftOut) {
	sort.Slice(list, func(i, j int) bool { return list[i].PositionID < list[j].PositionID })
}

// entryComparable says why a report's entry cannot be compared with the offer, or
// "" when it can.
func entryComparable(r domain.PositionPnL) string {
	switch {
	case !r.Complete:
		return leftIncomplete
	case r.Expected == nil:
		note := r.ExpectedNote
		if note == "" {
			note = "no offer was kept"
		}
		return leftNoOffer + note
	case !r.Expected.Long.BaseQty.IsPositive() || !r.Expected.Short.BaseQty.IsPositive():
		return leftNoBaseQty
	case !r.Expected.Long.ExpectedPrice.IsPositive() || !r.Expected.Short.ExpectedPrice.IsPositive():
		return leftNoQuote
	}
	return ""
}

// entryFigures sets what each offer showed at entry beside what was filled, for
// the positions opened within the days: slippage per venue, and the spread per
// strategy.
func entryFigures(reports []domain.PositionPnL, positions map[string]*domain.Position, from, to string) ([]domain.VenueSlippage, []domain.EntrySpread, []domain.PnLLeftOut) {
	type slippage struct {
		legs         int
		cost, quoted decimal.Decimal // what the fills cost against the quotes, and what the quotes were worth
	}
	type spread struct {
		n                int
		expected, filled decimal.Decimal
	}
	byVenue := map[string]*slippage{}
	byStrategy := map[domain.ArbitrageType]*spread{}
	left := []domain.PnLLeftOut{}

	for _, r := range reports {
		p := positions[r.PositionID]
		if p == nil || p.OpenedAt == nil {
			left = leftOut(left, r.PositionID, leftNeverOpened)
			continue
		}
		if !inDays(utcDay(*p.OpenedAt), from, to) {
			continue
		}
		if reason := entryComparable(r); reason != "" {
			left = leftOut(left, r.PositionID, reason)
			continue
		}

		for _, leg := range []struct {
			venue string
			s     domain.LegSlippage
		}{{r.Long.ExchangeID, r.Expected.Long}, {r.Short.ExchangeID, r.Expected.Short}} {
			v := byVenue[leg.venue]
			if v == nil {
				v = &slippage{}
				byVenue[leg.venue] = v
			}
			v.legs++
			v.cost = v.cost.Add(leg.s.SlippageCost)
			v.quoted = v.quoted.Add(leg.s.ExpectedPrice.Mul(leg.s.BaseQty))
		}
		s := byStrategy[r.Strategy]
		if s == nil {
			s = &spread{}
			byStrategy[r.Strategy] = s
		}
		s.n++
		s.expected = s.expected.Add(r.Expected.EntrySpreadPct)
		s.filled = s.filled.Add(r.Expected.FilledEntrySpreadPct)
	}

	slippages := make([]domain.VenueSlippage, 0, len(byVenue))
	for venue, v := range byVenue {
		slippages = append(slippages, domain.VenueSlippage{
			Venue: venue, Legs: v.legs, SlippageBp: v.cost.Div(v.quoted).Mul(basisPoints),
		})
	}
	sort.Slice(slippages, func(i, j int) bool { return slippages[i].Venue < slippages[j].Venue })

	spreads := make([]domain.EntrySpread, 0, len(byStrategy))
	for strategy, s := range byStrategy {
		n := decimal.NewFromInt(int64(s.n))
		spreads = append(spreads, domain.EntrySpread{
			Strategy: strategy, Positions: s.n, ExpectedPct: s.expected.Div(n), FilledPct: s.filled.Div(n),
		})
	}
	sort.Slice(spreads, func(i, j int) bool { return spreads[i].Strategy < spreads[j].Strategy })

	sortLeftOut(left)
	return slippages, spreads, left
}

// holdTime summarizes the hold times of some positions, in seconds. There is at
// least one.
func holdTime(reason domain.CloseReason, secs []int64) domain.HoldTime {
	sorted := append([]int64(nil), secs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum int64
	for _, s := range sorted {
		sum += s
	}
	n := len(sorted)
	median := sorted[n/2]
	if n%2 == 0 {
		median = (sorted[n/2-1] + sorted[n/2]) / 2
	}
	return domain.HoldTime{
		CloseReason: reason, Positions: n,
		MeanSecs: sum / int64(n), MedianSecs: median, MinSecs: sorted[0], MaxSecs: sorted[n-1],
	}
}

// holdFigures measures how long the positions closed within the days were held,
// from the position's opening to its closing: for all of them, and for each close
// reason. A position that is still held has no hold time yet and is not named.
func holdFigures(reports []domain.PositionPnL, positions map[string]*domain.Position, from, to string) (*domain.HoldTime, []domain.HoldTime, []domain.PnLLeftOut) {
	var every []int64
	byReason := map[domain.CloseReason][]int64{}
	left := []domain.PnLLeftOut{}

	for _, r := range reports {
		p := positions[r.PositionID]
		if p == nil || p.Status != domain.PositionStatusClosed {
			continue
		}
		if p.ClosedAt == nil {
			left = leftOut(left, r.PositionID, leftNoClosing)
			continue
		}
		if !inDays(utcDay(*p.ClosedAt), from, to) {
			continue
		}
		switch {
		case p.OpenedAt == nil:
			left = leftOut(left, r.PositionID, leftNoOpening)
			continue
		case p.ClosedAt.Before(*p.OpenedAt):
			left = leftOut(left, r.PositionID, leftBackwards)
			continue
		case !r.Complete:
			left = leftOut(left, r.PositionID, leftIncomplete)
			continue
		}
		secs := int64(p.ClosedAt.Sub(*p.OpenedAt) / time.Second)
		every = append(every, secs)
		byReason[p.CloseReason] = append(byReason[p.CloseReason], secs)
	}

	var all *domain.HoldTime
	if len(every) > 0 {
		h := holdTime("", every)
		all = &h
	}
	reasons := make([]domain.HoldTime, 0, len(byReason))
	for reason, secs := range byReason {
		reasons = append(reasons, holdTime(reason, secs))
	}
	sort.Slice(reasons, func(i, j int) bool { return reasons[i].CloseReason < reasons[j].CloseReason })

	sortLeftOut(left)
	return all, reasons, left
}
