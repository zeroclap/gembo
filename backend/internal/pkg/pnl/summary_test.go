package pnl

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// closedFunding is a funding position whose open orders were sent at `at`, which
// finished opening 30 seconds later, was held for `hold` from then and closed for
// `reason`, with its stored report. Its offer quoted 10000 on both sides, with an
// open spread of `spread` percent, and each leg filled `qty` base units, at the
// long and short prices given, on the venues given. It closed at 10000 on both
// legs.
func closedFunding(t *testing.T, id string, at time.Time, hold time.Duration, reason domain.CloseReason,
	venues [2]string, spread, qty, longFill, shortFill string) (domain.PositionPnL, domain.Position) {
	t.Helper()
	return closedFundingQuoted(t, "10000", id, at, hold, reason, venues, spread, qty, longFill, shortFill)
}

// closedFundingQuoted is closedFunding for an offer that quoted `quote` on both
// sides, and a close at that price.
func closedFundingQuoted(t *testing.T, quote, id string, at time.Time, hold time.Duration, reason domain.CloseReason,
	venues [2]string, spread, qty, longFill, shortFill string) (domain.PositionPnL, domain.Position) {
	t.Helper()
	l := newLedger()
	opened := at.Add(30 * time.Second)
	closed := opened.Add(hold)
	p := l.position
	p.ID, p.CloseReason = id, reason
	p.OpenedAt, p.ClosedAt = &opened, &closed
	p.LongExchangeID, p.ShortExchangeID = venues[0], venues[1]
	p.LongContractSize, p.ShortContractSize = dec("1"), dec("1")
	p.Snapshot = snapshot(t, domain.Arbitrage{Type: domain.ArbitrageTypeFunding, Funding: &domain.FundingArbitrage{
		Long:       domain.ArbitrageLeg{ExchangeID: venues[0], Ask: dec(quote)},
		Short:      domain.ArbitrageLeg{ExchangeID: venues[1], Bid: dec(quote)},
		OpenSpread: dec(spread),
	}})
	l.order("long", "open", at, qty+"@"+longFill+"/0")
	l.order("short", "open", at, qty+"@"+shortFill+"/0")
	l.order("long", "close", closed, qty+"@"+quote+"/0")
	l.order("short", "close", closed, qty+"@"+quote+"/0")
	report := l.compute()
	if !report.Complete || report.Expected == nil {
		t.Fatalf("%s: complete %v, issues %v, note %q", id, report.Complete, report.Issues, report.ExpectedNote)
	}
	return report, *p
}

// book is the stored reports and the positions of a user.
type book struct {
	reports   []domain.PositionPnL
	positions []domain.Position
}

func (b *book) add(r domain.PositionPnL, p domain.Position) {
	b.reports = append(b.reports, r)
	b.positions = append(b.positions, p)
}

func (b *book) summarize(from, to string) domain.PnLSummary {
	return Summarize(b.reports, b.positions, from, to)
}

var (
	day10 = time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
	day11 = time.Date(2026, 3, 11, 9, 0, 0, 0, time.UTC)
)

// threeClosed holds three closed funding positions. Slippage is in basis points,
// positive worse than the quote of 10000; each leg weighs what its quote was worth,
// which at one price is the base quantity it opened with.
//
//	pos-1  1 base  held 1 h   target_reached  long bybit +2, short okx +3    opened 10 March
//	pos-2  3 base  held 3 h   normal          long bybit +1, short okx  0    opened 10 March
//	pos-3  2 base  held 10 h  target_reached  long okx   -1, short bybit -1  opened 11 March
func threeClosed(t *testing.T) *book {
	t.Helper()
	b := &book{}
	b.add(closedFunding(t, "pos-1", day10, time.Hour, domain.CloseReasonTargetReached,
		[2]string{"bybit", "okx"}, "0.01", "1", "10002", "9997"))
	b.add(closedFunding(t, "pos-2", day10.Add(2*time.Hour), 3*time.Hour, domain.CloseReasonNormal,
		[2]string{"bybit", "okx"}, "0.03", "3", "10001", "10000"))
	b.add(closedFunding(t, "pos-3", day11, 10*time.Hour, domain.CloseReasonTargetReached,
		[2]string{"okx", "bybit"}, "0.02", "2", "9999", "10001"))
	return b
}

func slippageOf(s domain.PnLSummary) map[string]string {
	out := map[string]string{}
	for _, v := range s.EntrySlippage {
		out[v.Venue] = v.SlippageBp.Round(4).String()
	}
	return out
}

func leftOutOf(list []domain.PnLLeftOut) map[string]string {
	out := map[string]string{}
	for _, l := range list {
		out[l.PositionID] = l.Reason
	}
	return out
}

func TestSummarizeByCloseReason(t *testing.T) {
	b := threeClosed(t)
	// A closed position that has no close reason, as one made before it was kept.
	r, p := closedFunding(t, "pos-4", day10, time.Hour, "", [2]string{"bybit", "okx"}, "0", "1", "10000", "10000")
	b.add(r, p)

	got := b.summarize("", "")

	keys := map[string]string{}
	var net, total string
	for _, row := range got.ByCloseReason {
		keys[row.Key] = row.Net.String()
		net += row.Net.String() + " "
	}
	// pos-1 and pos-3 net -5 and 4; pos-2 -3; pos-4 0.
	if len(got.ByCloseReason) != 3 || keys[""] != "0" || keys["normal"] != "-3" || keys["target_reached"] != "-1" {
		t.Errorf("by close reason = %v", keys)
	}
	if got.ByCloseReason[0].Key != "" || got.ByCloseReason[2].Key != "target_reached" {
		t.Errorf("by close reason is not in key order: %v", keys)
	}
	if total = got.Total[0].Net.String(); total != "-4" {
		t.Errorf("total = %s, want -4 (by close reason: %s)", total, net)
	}

	// The days limit what is added up, as they do for every other breakdown.
	first := b.summarize("2026-03-11", "")
	if len(first.ByCloseReason) != 1 || first.ByCloseReason[0].Key != "target_reached" || first.ByCloseReason[0].Net.String() != "4" {
		t.Errorf("from 11 March = %+v", first.ByCloseReason)
	}

	// A report with no position among those given has no close reason.
	orphan := Summarize(b.reports, nil, "", "")
	if len(orphan.ByCloseReason) != 1 || orphan.ByCloseReason[0].Key != "" || orphan.ByCloseReason[0].Net.String() != "-4" {
		t.Errorf("without positions = %+v", orphan.ByCloseReason)
	}
}

// Each leg's slippage in basis points, weighted by the base quantity it opened
// with, for the venue of the leg, whichever side it was on.
func TestSummarizeEntrySlippagePerVenue(t *testing.T) {
	got := threeClosed(t).summarize("", "")

	// bybit: (2*1 + 1*3 - 1*2) / 6 over three legs; okx: (3*1 + 0*3 - 1*2) / 6. All
	// are quoted at 10000, so a leg weighs its base quantity.
	if want := map[string]string{"bybit": "0.5", "okx": "0.1667"}; len(got.EntrySlippage) != 2 || slippageOf(got)["bybit"] != want["bybit"] || slippageOf(got)["okx"] != want["okx"] {
		t.Errorf("slippage = %v, want %v", slippageOf(got), want)
	}
	if got.EntrySlippage[0].Venue != "bybit" || got.EntrySlippage[0].Legs != 3 || got.EntrySlippage[1].Legs != 3 {
		t.Errorf("slippage = %+v, want bybit first and three legs each", got.EntrySlippage)
	}
	if len(got.EntryLeftOut) != 0 {
		t.Errorf("left out = %v", got.EntryLeftOut)
	}

	// An entry is placed in the day it opened, not the day it closed or was paid.
	second := threeClosed(t).summarize("2026-03-11", "2026-03-11")
	if len(second.EntrySlippage) != 2 || slippageOf(second)["bybit"] != "-1" || slippageOf(second)["okx"] != "-1" || second.EntrySlippage[0].Legs != 1 {
		t.Errorf("only pos-3 opened on 11 March: %+v", second.EntrySlippage)
	}
	empty := threeClosed(t).summarize("2026-03-12", "")
	if len(empty.EntrySlippage) != 0 || len(empty.EntrySpread) != 0 || len(empty.EntryLeftOut) != 0 {
		t.Errorf("nothing opened from 12 March: %+v", empty)
	}
}

// Across symbols a leg weighs what its quote was worth, not the base units it
// opened with: 1000 units of a symbol quoted at 1 are worth a tenth of 1 unit of
// one quoted at 10000, whatever their base quantities say.
func TestSummarizeEntrySlippageIsWeightedByWhatTheQuotesWereWorth(t *testing.T) {
	b := &book{}
	venues := [2]string{"bybit", "okx"}
	// Cheap: 1000 units quoted at 1, long filled 0.001 over (10 bp), short filled
	// 0.001 under (10 bp). Dear: 1 unit quoted at 10000, long 2 over (2 bp), short
	// 3 under (3 bp).
	b.add(closedFundingQuoted(t, "1", "cheap", day10, time.Hour, domain.CloseReasonNormal, venues, "0", "1000", "1.001", "0.999"))
	b.add(closedFundingQuoted(t, "10000", "dear", day10, time.Hour, domain.CloseReasonNormal, venues, "0", "1", "10002", "9997"))

	got := b.summarize("", "")

	// bybit: (1 + 2) / (1000 + 10000) = 2.7273 bp; by base units it would be 9.99.
	// okx: (1 + 3) / 11000 = 3.6364 bp; by base units, 10.
	if want := map[string]string{"bybit": "2.7273", "okx": "3.6364"}; slippageOf(got)["bybit"] != want["bybit"] || slippageOf(got)["okx"] != want["okx"] {
		t.Errorf("slippage = %v, want %v", slippageOf(got), want)
	}

	// It is the cost of the fills against the quotes over what the quotes were
	// worth, whichever way it is added up: the same figure as the sum of each leg's
	// slippage cost.
	var cost, quoted string
	for _, r := range b.reports {
		cost += r.Expected.Long.SlippageCost.String() + " "
		quoted += r.Expected.Long.ExpectedPrice.Mul(r.Expected.Long.BaseQty).String() + " "
	}
	if cost != "1 2 " || quoted != "1000 10000 " {
		t.Errorf("long legs cost %q against quotes worth %q", cost, quoted)
	}
}

// A stored report with no quote to weigh by is named, not divided by.
func TestSummarizeLeavesOutAReportWithNoQuote(t *testing.T) {
	b := threeClosed(t)
	r, p := closedFunding(t, "no-quote", day10, time.Hour, domain.CloseReasonNormal, [2]string{"bybit", "okx"}, "0", "1", "10000", "10000")
	r.Expected.Short.ExpectedPrice = dec("0")
	b.add(r, p)

	got := b.summarize("", "")

	if have := leftOutOf(got.EntryLeftOut); len(have) != 1 || have["no-quote"] != leftNoQuote {
		t.Errorf("left out = %v", have)
	}
	if got.EntrySlippage[0].Legs != 3 || slippageOf(got)["bybit"] != "0.5" {
		t.Errorf("slippage = %+v, want the three positions alone", got.EntrySlippage)
	}
}

// The spread the offer showed beside the spread the fills gave, each position
// counting once, one row for each strategy.
func TestSummarizeEntrySpreadPerStrategy(t *testing.T) {
	b := threeClosed(t)
	got := b.summarize("", "")

	if len(got.EntrySpread) != 1 {
		t.Fatalf("entry spread = %+v", got.EntrySpread)
	}
	s := got.EntrySpread[0]
	// Offered (0.01 + 0.03 + 0.02) / 3; filled (-0.0500025 - 0.0099995 + 0.02) / 3.
	if s.Strategy != domain.ArbitrageTypeFunding || s.Positions != 3 || !s.ExpectedPct.Equal(dec("0.02")) ||
		s.FilledPct.Round(6).String() != "-0.013334" {
		t.Errorf("funding = %+v", s)
	}

	// A spread position is its own row: what it promised is not a funding position's.
	r, p := closedFunding(t, "pos-5", day10, time.Hour, domain.CloseReasonTargetReached,
		[2]string{"bybit", "okx"}, "0", "1", "10000", "10000")
	r.Strategy, r.Expected.EntrySpreadPct, r.Expected.FilledEntrySpreadPct = domain.ArbitrageTypeSpread, dec("0.5"), dec("0.4")
	b.add(r, p)
	got = b.summarize("", "")
	if len(got.EntrySpread) != 2 || got.EntrySpread[0].Strategy != domain.ArbitrageTypeFunding || got.EntrySpread[1].Strategy != domain.ArbitrageTypeSpread {
		t.Fatalf("entry spread = %+v, want funding and then spread", got.EntrySpread)
	}
	if s := got.EntrySpread[1]; s.Positions != 1 || !s.ExpectedPct.Equal(dec("0.5")) || !s.FilledPct.Equal(dec("0.4")) {
		t.Errorf("spread = %+v", s)
	}
}

// A position that cannot be compared is named with the reason and is in no
// figure; one outside the days is not named.
func TestSummarizeNamesWhatTheEntryFiguresLeaveOut(t *testing.T) {
	b := threeClosed(t)
	venues := [2]string{"bybit", "okx"}
	add := func(id string, change func(*domain.PositionPnL, *domain.Position)) {
		t.Helper()
		r, p := closedFunding(t, id, day10, time.Hour, domain.CloseReasonNormal, venues, "0.01", "1", "10050", "9950")
		change(&r, &p)
		b.add(r, p)
	}
	add("incomplete", func(r *domain.PositionPnL, _ *domain.Position) {
		r.Complete, r.Issues = false, []string{"long leg: 1 fills state no fee"}
	})
	add("legacy", func(r *domain.PositionPnL, _ *domain.Position) {
		r.Expected, r.ExpectedNote = nil, "no opportunity snapshot was taken at open"
	})
	add("legacy without a note", func(r *domain.PositionPnL, _ *domain.Position) { r.Expected, r.ExpectedNote = nil, "" })
	add("stored before base quantities", func(r *domain.PositionPnL, _ *domain.Position) {
		r.Expected.Short.BaseQty = dec("0")
	})
	add("never opened", func(_ *domain.PositionPnL, p *domain.Position) { p.OpenedAt = nil })
	add("outside the days", func(r *domain.PositionPnL, p *domain.Position) {
		opened := day11.Add(24 * time.Hour)
		p.OpenedAt = &opened
		r.Complete = false // would be named were it inside
	})
	// A report with no position cannot be placed in a day.
	orphan, _ := closedFunding(t, "orphan", day10, time.Hour, "", venues, "0.01", "1", "10050", "9950")
	b.reports = append(b.reports, orphan)

	got := b.summarize("2026-03-10", "2026-03-11")

	want := map[string]string{
		"incomplete":                    leftIncomplete,
		"legacy":                        leftNoOffer + "no opportunity snapshot was taken at open",
		"legacy without a note":         leftNoOffer + "no offer was kept",
		"stored before base quantities": leftNoBaseQty,
		"never opened":                  leftNeverOpened,
		"orphan":                        leftNeverOpened,
	}
	have := leftOutOf(got.EntryLeftOut)
	if len(have) != len(want) || len(got.EntryLeftOut) != len(want) {
		t.Errorf("left out = %v, want %v", have, want)
	}
	for id, reason := range want {
		if have[id] != reason {
			t.Errorf("%s: left out for %q, want %q", id, have[id], reason)
		}
	}
	for i := 1; i < len(got.EntryLeftOut); i++ {
		if got.EntryLeftOut[i-1].PositionID > got.EntryLeftOut[i].PositionID {
			t.Errorf("left out is not in position order: %v", got.EntryLeftOut)
		}
	}
	// None of them is in the figures: the three positions of the fixture alone.
	if s := got.EntrySpread; len(s) != 1 || s[0].Positions != 3 {
		t.Errorf("entry spread = %+v, want the three complete positions", s)
	}
	if got.EntrySlippage[0].Legs != 3 {
		t.Errorf("slippage = %+v, want three legs a venue", got.EntrySlippage)
	}
}

func TestSummarizeHoldTime(t *testing.T) {
	got := threeClosed(t).summarize("", "")

	// 1 h, 3 h and 10 h: 14 h in all.
	all := got.HoldTime
	if all == nil || all.CloseReason != "" || all.Positions != 3 || all.MeanSecs != 16800 || all.MedianSecs != 10800 ||
		all.MinSecs != 3600 || all.MaxSecs != 36000 {
		t.Fatalf("hold time = %+v", all)
	}
	// target_reached held 1 h and 10 h, so its median is the mean of the two.
	if len(got.HoldByCloseReason) != 2 {
		t.Fatalf("by close reason = %+v", got.HoldByCloseReason)
	}
	normal, target := got.HoldByCloseReason[0], got.HoldByCloseReason[1]
	if normal.CloseReason != domain.CloseReasonNormal || normal.Positions != 1 || normal.MeanSecs != 10800 || normal.MedianSecs != 10800 ||
		normal.MinSecs != 10800 || normal.MaxSecs != 10800 {
		t.Errorf("normal = %+v", normal)
	}
	if target.CloseReason != domain.CloseReasonTargetReached || target.Positions != 2 || target.MeanSecs != 19800 || target.MedianSecs != 19800 ||
		target.MinSecs != 3600 || target.MaxSecs != 36000 {
		t.Errorf("target_reached = %+v", target)
	}
	if len(got.HoldLeftOut) != 0 {
		t.Errorf("left out = %v", got.HoldLeftOut)
	}

	// A position is placed in the day it closed. Two closed on 10 March.
	first := threeClosed(t).summarize("2026-03-10", "2026-03-10")
	if h := first.HoldTime; h == nil || h.Positions != 2 || h.MeanSecs != 7200 || h.MedianSecs != 7200 {
		t.Errorf("closed on 10 March = %+v", h)
	}
	// One opened on the 10th and closed on the 11th, by its closing day.
	b := &book{}
	r, p := closedFunding(t, "overnight", day10.Add(14*time.Hour), 6*time.Hour, domain.CloseReasonTimeout,
		[2]string{"bybit", "okx"}, "0", "1", "10000", "10000")
	b.add(r, p)
	if h := b.summarize("2026-03-11", "").HoldTime; h == nil || h.Positions != 1 || h.MeanSecs != 21600 {
		t.Errorf("closed on 11 March = %+v", h)
	}
	if h := b.summarize("", "2026-03-10").HoldTime; h != nil {
		t.Errorf("not closed by 10 March = %+v", h)
	}
}

func TestSummarizeNamesWhatTheHoldTimeLeavesOut(t *testing.T) {
	b := threeClosed(t)
	venues := [2]string{"bybit", "okx"}
	add := func(id string, change func(*domain.PositionPnL, *domain.Position)) {
		t.Helper()
		r, p := closedFunding(t, id, day10, time.Hour, domain.CloseReasonNormal, venues, "0.01", "1", "10050", "9950")
		change(&r, &p)
		b.add(r, p)
	}
	add("incomplete", func(r *domain.PositionPnL, _ *domain.Position) { r.Complete = false })
	add("no closing time", func(_ *domain.PositionPnL, p *domain.Position) { p.ClosedAt = nil })
	add("no opening time", func(_ *domain.PositionPnL, p *domain.Position) { p.OpenedAt = nil })
	add("backwards", func(_ *domain.PositionPnL, p *domain.Position) {
		early := p.OpenedAt.Add(-time.Minute)
		p.ClosedAt = &early
	})
	// Still held: no hold time yet, which is not something that is missing.
	add("held", func(_ *domain.PositionPnL, p *domain.Position) { p.Status, p.ClosedAt = domain.PositionStatusOpen, nil })
	add("outside the days", func(_ *domain.PositionPnL, p *domain.Position) {
		late := day11.Add(48 * time.Hour)
		p.ClosedAt = &late
	})

	got := b.summarize("2026-03-10", "2026-03-11")

	want := map[string]string{
		"incomplete":      leftIncomplete,
		"no closing time": leftNoClosing,
		"no opening time": leftNoOpening,
		"backwards":       leftBackwards,
	}
	have := leftOutOf(got.HoldLeftOut)
	if len(have) != len(want) || len(got.HoldLeftOut) != len(want) {
		t.Errorf("left out = %v, want %v", have, want)
	}
	for id, reason := range want {
		if have[id] != reason {
			t.Errorf("%s: left out for %q, want %q", id, have[id], reason)
		}
	}
	if got.HoldTime.Positions != 3 {
		t.Errorf("hold time = %+v, want the three complete closed positions", got.HoldTime)
	}
	// A closing time that is not stored cannot be placed in a day: always named.
	if _, named := leftOutOf(b.summarize("2026-04-01", "").HoldLeftOut)["no closing time"]; !named {
		t.Error("a closed position with no closing time is not named when the days exclude the rest")
	}
}

// With nothing to report, every list is empty and not null, and there is no
// hold time, so that a reader tells nothing from a missing field.
func TestSummarizeOfNothing(t *testing.T) {
	raw, err := json.Marshal(Summarize(nil, nil, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{`"by_close_reason":[]`, `"entry_slippage":[]`, `"entry_spread":[]`, `"hold_by_close_reason":[]`} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing %s", got, want)
		}
	}
	for _, not := range []string{`"hold_time"`, `"entry_left_out"`, `"hold_left_out"`} {
		if strings.Contains(got, not) {
			t.Errorf("%s holds %s", got, not)
		}
	}
}

func TestHoldTimeOfAnEvenAndAnOddNumber(t *testing.T) {
	odd := holdTime("", []int64{50, 10, 30})
	if odd.MedianSecs != 30 || odd.MeanSecs != 30 || odd.MinSecs != 10 || odd.MaxSecs != 50 {
		t.Errorf("odd = %+v", odd)
	}
	even := holdTime(domain.CloseReasonTimeout, []int64{10, 41, 20, 31})
	if even.MedianSecs != 25 || even.MeanSecs != 25 || even.Positions != 4 || even.CloseReason != domain.CloseReasonTimeout {
		t.Errorf("even = %+v", even)
	}
}
