// Package dealreport adds up many deals (issue #212, design in #205). Each deal
// is first assembled by internal/pkg/dealtrace, which defines every per-deal
// figure; this package only groups and aggregates them. It reads nothing and
// computes no P&L.
//
// A group holds the deals with one value of the report's dimension:
//
//   - venue: a deal is in the group of each of its two venues, with its whole
//     result, so these groups do not add up to the total. Their slippage is of
//     the legs on that venue only.
//   - strategy: funding or spread.
//   - close_reason: why the deal ended; "refused", "failed" or "cancelled" for
//     one that ended that way, and "not_ended" for one that has not.
//   - actor: who asked for the last close (operator, spread_monitor, reactor),
//     or, with no close asked for, who ended it; "unknown" where the deal does
//     not say and "not_ended" for one that has not ended.
//   - apr_band: the offer's net APR after fees, in percent: <10, 10-25, 25-50,
//     50-100, >=100; "unknown" for a spread deal and one with no typed offer.
//   - top_usd_band: what could be traded at the offer's quoted prices going in,
//     in USD: <1k, 1k-10k, >=10k; "unknown" when not known.
//
// A band includes its lower edge. Within a group:
//
//   - A refused deal (issue #215) counts in Deals and in why deals ended, and is
//     named with the ones left out. It is in no other figure: nothing was sent,
//     and the offer it was refused on is not one that was taken.
//   - Realized net adds up the deals that ended with a complete stored P&L, a
//     failed open's costs included.
//   - Expected and compared net are over the same deals: closed, complete and
//     with an expected net. Edge captured is over those expected above zero:
//     its median, and per currency net over expected net.
//   - Funding is over funding deals closed with a complete P&L and an expected
//     funding; the paid-7d baseline over those of them that have one.
//   - Slippage is of each leg of a deal with a complete P&L, held or closed, each
//     leg counting once: its own fills are weighted by base quantity.
//   - Hold time, exit quality and offer drift are over the deals that have them.
//   - A median is the mean of the two middle values of an even number; p90 is
//     the nearest rank.
//
// Every deal that is not in the edge figures is named once, with why. Nothing is
// estimated in its place.
package dealreport

import (
	"math"
	"slices"
	"sort"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealtrace"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
)

// The keys of a group that are no value of the dimension.
const (
	KeyUnknown  = "unknown"
	KeyNotEnded = "not_ended"
)

var (
	aprBands = []band{{"<10", 10}, {"10-25", 25}, {"25-50", 50}, {"50-100", 100}, {">=100", math.MaxInt64}}
	topBands = []band{{"<1k", 1000}, {"1k-10k", 10000}, {">=10k", math.MaxInt64}}
)

// band is the values below under that no earlier band holds.
type band struct {
	key   string
	under int64
}

func bandOf(bands []band, v decimal.NullDecimal) string {
	if !v.Valid {
		return KeyUnknown
	}
	for _, b := range bands {
		if v.Decimal.LessThan(decimal.NewFromInt(b.under)) {
			return b.key
		}
	}
	return bands[len(bands)-1].key
}

// Options is what a report is of. From and To only name the days the deals were
// read for.
type Options struct {
	From, To string
	By       domain.DealReportBy
	Strategy domain.ArbitrageType
}

// deal is one deal with its trace.
type deal struct {
	trace       domain.DealTrace
	long, short string
	currency    string
}

// Build is the report over these deals.
func Build(records []domain.DealRecord, o Options) domain.DealReport {
	out := domain.DealReport{
		From: o.From, To: o.To, By: o.By, Strategy: o.Strategy,
		Groups: []domain.DealReportGroup{}, LeftOut: []domain.DealLeftOut{}, Rules: []domain.DealReportRules{},
	}
	total := newGroup("total", "")
	groups := map[string]*group{}
	for _, rec := range records {
		symbol, long, short := dealtrace.Trade(rec)
		d := deal{trace: dealtrace.Assemble(rec), long: long, short: short}
		if d.currency = d.trace.Result.Currency; d.currency == "" {
			d.currency = pnl.Currency(symbol, long, short)
		}
		total.add(d)
		for _, key := range keys(o.By, d) {
			g := groups[key]
			if g == nil {
				venue := ""
				if o.By == domain.DealsByVenue {
					venue = key
				}
				g = newGroup(key, venue)
				groups[key] = g
			}
			g.add(d)
		}
		if r := d.trace.Rules; r != nil {
			row := domain.DealReportRules{
				DealID: rec.Deal.ID, PositionID: rec.Deal.PositionID, TraceRules: *r, Gaps: []string{},
			}
			for _, gap := range d.trace.Gaps {
				if gap.Phase == domain.PhaseRules {
					row.Gaps = append(row.Gaps, gap.Reason)
				}
			}
			out.Rules = append(out.Rules, row)
		}
		if why := d.trace.Result.NoEdge; why != nil {
			out.LeftOut = append(out.LeftOut, domain.DealLeftOut{
				DealID: rec.Deal.ID, PositionID: rec.Deal.PositionID, Reason: why.Reason, Detail: why.Detail,
			})
		}
	}
	out.Total = total.result()
	for _, key := range ordered(o.By, groups) {
		out.Groups = append(out.Groups, groups[key].result())
	}
	return out
}

// keys are the groups of a deal in a dimension.
func keys(by domain.DealReportBy, d deal) []string {
	t := d.trace
	ended := dealtrace.Ended(t.Deal.State)
	switch by {
	case domain.DealsByVenue:
		venues := []string{}
		for _, v := range []string{d.long, d.short} {
			if v != "" && !slices.Contains(venues, v) {
				venues = append(venues, v)
			}
		}
		return venues
	case domain.DealsByStrategy:
		return []string{string(t.Deal.Strategy)}
	case domain.DealsByCloseReason:
		if !ended {
			return []string{KeyNotEnded}
		}
		return []string{endReason(t)}
	case domain.DealsByActor:
		if !ended {
			return []string{KeyNotEnded}
		}
		return []string{actor(t)}
	case domain.DealsByAPRBand:
		return []string{bandOf(aprBands, t.Offer.NetAPRPct)}
	case domain.DealsByTopUSDBand:
		return []string{bandOf(topBands, t.Offer.EntryTopUSD)}
	}
	return nil
}

// endReason is why an ended deal ended.
func endReason(t domain.DealTrace) string {
	switch {
	case dealtrace.Refused(t.Deal):
		return domain.DealEndRefused
	case t.Deal.State == domain.DealStateFailed:
		return string(domain.DealStateFailed)
	case t.Deal.EndReason == "":
		return KeyUnknown
	}
	return t.Deal.EndReason
}

// actor is who asked for the close of an ended deal, or who ended it.
func actor(t domain.DealTrace) string {
	kind := domain.ActorKind("")
	if t.Exit.RequestedBy != nil {
		kind = t.Exit.RequestedBy.Kind
	} else {
		for _, e := range t.Events {
			switch e.Kind {
			// A refusal by the API leaves only the not_sent event, by who asked.
			case domain.EventClosed, domain.EventFailed, domain.EventCancelled, domain.EventNotSent, domain.EventExpired:
				kind = e.Actor.Kind
			}
		}
	}
	if kind == "" {
		return KeyUnknown
	}
	return string(kind)
}

// ordered are the keys of the groups: bands in their order, and the rest by name.
func ordered(by domain.DealReportBy, groups map[string]*group) []string {
	var bands []band
	switch by {
	case domain.DealsByAPRBand:
		bands = aprBands
	case domain.DealsByTopUSDBand:
		bands = topBands
	}
	out := make([]string, 0, len(groups))
	for key := range groups {
		out = append(out, key)
	}
	sort.Strings(out)
	rank := func(key string) int {
		if i := slices.IndexFunc(bands, func(b band) bool { return b.key == key }); i >= 0 {
			return i
		}
		return len(bands)
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

// money is the sums of a group in one currency.
type money struct {
	domain.DealReportMoney
	edgeNet, edgeExpected decimal.Decimal
}

// group collects the deals of one key.
type group struct {
	out domain.DealReportGroup
	// venue limits the slippage to the legs on it; "" takes every leg.
	venue                                 string
	money                                 map[string]*money
	edges, exitQuality, aprDrift, spreads []decimal.Decimal
	holds                                 []decimal.Decimal
	slippage                              map[string][]decimal.Decimal
	reasons                               map[string]int
}

func newGroup(key, venue string) *group {
	return &group{
		out: domain.DealReportGroup{Key: key}, venue: venue,
		money: map[string]*money{}, slippage: map[string][]decimal.Decimal{}, reasons: map[string]int{},
	}
}

func (g *group) moneyOf(currency string) *money {
	m := g.money[currency]
	if m == nil {
		m = &money{DealReportMoney: domain.DealReportMoney{Currency: currency}}
		g.money[currency] = m
	}
	return m
}

func (g *group) add(d deal) {
	t := d.trace
	r := t.Result
	g.out.Deals++
	if dealtrace.Refused(t.Deal) {
		g.reasons[endReason(t)]++
		return
	}
	closed := t.Deal.State == domain.DealStateClosed
	if closed {
		g.out.Closed++
	}
	if dealtrace.Ended(t.Deal.State) {
		g.reasons[endReason(t)]++
		if r.Complete {
			g.out.Complete++
			m := g.moneyOf(d.currency)
			m.RealizedDeals++
			m.RealizedNet = m.RealizedNet.Add(r.Net.Decimal)
		}
	}
	if r.ExpectedNet.Valid {
		m := g.moneyOf(d.currency)
		m.ComparedDeals++
		m.ExpectedNet = m.ExpectedNet.Add(r.ExpectedNet.Decimal)
		m.ComparedNet = m.ComparedNet.Add(r.Net.Decimal)
	}
	if r.EdgeCaptured.Valid {
		g.edges = append(g.edges, r.EdgeCaptured.Decimal)
		m := g.moneyOf(d.currency)
		m.edgeNet = m.edgeNet.Add(r.Net.Decimal)
		m.edgeExpected = m.edgeExpected.Add(r.ExpectedNet.Decimal)
	}
	if f := t.Funding; f != nil && closed && r.Complete && f.Expected.Valid && f.Paid.Valid {
		m := g.moneyOf(d.currency)
		m.FundingDeals++
		m.FundingExpected = m.FundingExpected.Add(f.Expected.Decimal)
		m.FundingPaid = m.FundingPaid.Add(f.Paid.Decimal)
		if f.Paid7dBaseline.Valid {
			m.BaselineDeals++
			m.BaselineExpected = m.BaselineExpected.Add(f.Paid7dBaseline.Decimal)
			m.BaselinePaid = m.BaselinePaid.Add(f.Paid.Decimal)
		}
	}
	if r.Complete {
		for _, leg := range []*domain.TraceLeg{t.Entry.Long, t.Entry.Short} {
			if leg != nil && (g.venue == "" || leg.Venue == g.venue) {
				g.slippage[leg.Venue] = append(g.slippage[leg.Venue], leg.SlippageBp)
			}
		}
	}
	if s := t.Held.HoldSecs; s != nil && closed {
		g.holds = append(g.holds, decimal.NewFromInt(*s))
	}
	if q := t.Exit.QualityPct; q.Valid {
		g.exitQuality = append(g.exitQuality, q.Decimal)
	}
	if drift := t.Offer.Drift; drift != nil {
		if drift.NetAPRDelta.Valid {
			g.aprDrift = append(g.aprDrift, drift.NetAPRDelta.Decimal)
		}
		if drift.NetSpreadDelta.Valid {
			g.spreads = append(g.spreads, drift.NetSpreadDelta.Decimal)
		}
	}
}

func (g *group) result() domain.DealReportGroup {
	out := g.out
	out.Money = []domain.DealReportMoney{}
	for _, m := range g.money {
		if m.edgeExpected.IsPositive() {
			m.EdgeWeighted = decimal.NewNullDecimal(m.edgeNet.Div(m.edgeExpected))
		}
		out.Money = append(out.Money, m.DealReportMoney)
	}
	sort.Slice(out.Money, func(i, j int) bool { return out.Money[i].Currency < out.Money[j].Currency })

	out.EdgeDeals, out.EdgeMedian = len(g.edges), median(g.edges)
	out.ExitQualityDeals, out.ExitQualityMedianPct = len(g.exitQuality), median(g.exitQuality)
	out.NetAPRDriftDeals, out.NetAPRDriftMedian = len(g.aprDrift), median(g.aprDrift)
	out.NetSpreadDriftDeals, out.NetSpreadDriftMedian = len(g.spreads), median(g.spreads)

	out.HoldDeals = len(g.holds)
	if m := median(g.holds); m.Valid {
		secs := m.Decimal.IntPart()
		out.HoldP50 = &secs
	}

	out.Slippage = []domain.DealReportSlippage{}
	for venue, legs := range g.slippage {
		out.Slippage = append(out.Slippage, domain.DealReportSlippage{
			Venue: venue, Legs: len(legs), P50Bp: median(legs).Decimal, P90Bp: nearestRank(legs, 90),
		})
	}
	sort.Slice(out.Slippage, func(i, j int) bool { return out.Slippage[i].Venue < out.Slippage[j].Venue })

	out.CloseReasons = []domain.DealReportCount{}
	for reason, n := range g.reasons {
		out.CloseReasons = append(out.CloseReasons, domain.DealReportCount{Reason: reason, Deals: n})
	}
	sort.Slice(out.CloseReasons, func(i, j int) bool { return out.CloseReasons[i].Reason < out.CloseReasons[j].Reason })
	return out
}

func sorted(v []decimal.Decimal) []decimal.Decimal {
	out := slices.Clone(v)
	slices.SortFunc(out, func(a, b decimal.Decimal) int { return a.Cmp(b) })
	return out
}

// median is null of no values.
func median(v []decimal.Decimal) decimal.NullDecimal {
	n := len(v)
	if n == 0 {
		return decimal.NullDecimal{}
	}
	s := sorted(v)
	if n%2 == 1 {
		return decimal.NewNullDecimal(s[n/2])
	}
	return decimal.NewNullDecimal(s[n/2-1].Add(s[n/2]).Div(decimal.NewFromInt(2)))
}

// nearestRank is the smallest value that at least percent of the values are at
// or below. There is at least one.
func nearestRank(v []decimal.Decimal, percent int) decimal.Decimal {
	s := sorted(v)
	return s[(percent*len(s)+99)/100-1]
}
