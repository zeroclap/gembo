package e2epublic

import (
	"sort"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// Dist summarises a set of durations.
type Dist struct {
	N                       int
	P50, P90, P95, P99, Max time.Duration
}

func distOf(ds []time.Duration) Dist {
	if len(ds) == 0 {
		return Dist{}
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	rank := func(p float64) time.Duration {
		i := int(p*float64(len(s))+0.5) - 1 // nearest rank
		if i < 0 {
			i = 0
		}
		if i >= len(s) {
			i = len(s) - 1
		}
		return s[i]
	}
	return Dist{N: len(s), P50: rank(0.50), P90: rank(0.90), P95: rank(0.95), P99: rank(0.99), Max: s[len(s)-1]}
}

// MarketEvidence is what a required symbol's market looked like.
type MarketEvidence struct {
	Symbol string
	Market *domain.Market
	OK     bool
}

// TickerEvidence summarises the ticker observations of a required symbol.
type TickerEvidence struct {
	Symbol   string
	Polls    int  // API readings that returned a ticker
	Missing  int  // readings answered 404
	Valid    int  // distinct (by exchange timestamp) observations with no violation
	Invalid  int  // readings with at least one violation
	AgeAtAPI Dist // exchange timestamp -> API reading, valid observations
	// RecvLag is exchange timestamp -> collector receive time, over distinct
	// valid observations: the part of a quote's age that is ours and the
	// network's, not the venue's push cadence.
	RecvLag Dist
	Last    *domain.Ticker
	OK      bool
}

// FundingEvidence summarises the funding observations of a required symbol.
type FundingEvidence struct {
	Symbol  string
	Polls   int
	Missing int
	Invalid int
	Last    *FundingObs
	OK      bool
}

// Report is the verdict of a run plus the evidence behind it.
type Report struct {
	Spec    Spec
	Mode    string
	Commit  string
	Elapsed time.Duration

	// Violations are merged by (area, symbol, kind) and ordered; empty means
	// the run passed.
	Violations []Violation

	Markets []MarketEvidence
	Tickers []TickerEvidence
	Funding []FundingEvidence
	History []HistoryEvidence // empty for a venue whose history is not read
	Stored  []StoredEvidence  // what the collector stored of it, likewise
	// HistoryStatus is health's row for the venue, nil if it had none.
	HistoryStatus *HistoryStatusView
	HistoryWaited time.Duration // for the collector to read the required symbols
	Readback      []ReadbackResult
	Totals        Totals
	TotalsErr     string
	Polls         int

	// LogTail is the end of the collector and API logs, kept on failure so the
	// evidence shows what the processes said.
	LogTail string
}

// Passed reports whether no check failed.
func (r Report) Passed() bool { return len(r.Violations) == 0 }

// Evaluate judges the observed data against the spec. It is pure: all
// timestamps it needs are carried in d.
func Evaluate(spec Spec, d Data) Report {
	rep := Report{Spec: spec, Totals: d.Totals, TotalsErr: d.TotalsErr, Readback: d.Readback, Polls: d.Polls}
	var all []Violation

	for _, sym := range spec.Symbols {
		vs := CheckMarket(spec, sym, d.Markets[sym])
		rep.Markets = append(rep.Markets, MarketEvidence{Symbol: sym, Market: d.Markets[sym], OK: len(vs) == 0})
		all = append(all, vs...)

		te, vs := evaluateTickers(spec, sym, d.Tickers[sym], d.TickerMisses[sym])
		rep.Tickers = append(rep.Tickers, te)
		all = append(all, vs...)

		fe, vs := evaluateFunding(spec, sym, d.Funding[sym], d.FundingMiss[sym])
		rep.Funding = append(rep.Funding, fe)
		all = append(all, vs...)
	}

	history, hvs := evaluateHistory(spec, d.History)
	rep.History = history
	all = append(all, hvs...)

	stored, svs := evaluateStored(spec, d.Stored, d.History)
	rep.Stored, rep.HistoryStatus, rep.HistoryWaited = stored, d.Stored.Status, d.Stored.Waited
	all = append(all, svs...)

	for _, rb := range d.Readback {
		switch {
		case rb.Err != "":
			all = append(all, violation(AreaReadback, rb.Symbol, KindReadbackUnavailable,
				"%s: %s", rb.Kind, rb.Err))
		case !rb.Equal:
			all = append(all, violation(AreaReadback, rb.Symbol, KindReadbackMismatch,
				"%s: API differs from the stored value after %d attempts: %v", rb.Kind, rb.Attempts, rb.Diff))
		}
	}

	if d.APIErrCount > 0 {
		last := ""
		if n := len(d.APIErrors); n > 0 {
			last = d.APIErrors[n-1]
		}
		v := violation(AreaStack, "", KindAPIError, "%d API requests failed, last: %s", d.APIErrCount, last)
		v.Count = d.APIErrCount
		all = append(all, v)
	}
	all = append(all, d.Extra...)

	rep.Violations = mergeViolations(all)
	return rep
}

func evaluateTickers(spec Spec, symbol string, obs []TickerObs, misses int) (TickerEvidence, []Violation) {
	ev := TickerEvidence{Symbol: symbol, Polls: len(obs), Missing: misses}
	var vs []Violation

	seen := map[int64]bool{}
	var ages, lags []time.Duration
	hasChange := false
	for i, o := range obs {
		hasChange = hasChange || o.View.Change24h.Valid
		ovs := CheckTicker(spec, o)
		if i == len(obs)-1 {
			tk := o.View.Ticker
			ev.Last = &tk
		}
		if len(ovs) > 0 {
			ev.Invalid++
			vs = append(vs, ovs...)
			continue
		}
		ages = append(ages, o.At.Sub(o.View.SourceTime))
		key := o.View.SourceTime.UnixMilli()
		if seen[key] {
			continue
		}
		seen[key] = true
		lags = append(lags, o.View.ReceivedAt.Sub(o.View.SourceTime))
	}
	ev.Valid = len(seen)
	ev.AgeAtAPI, ev.RecvLag = distOf(ages), distOf(lags)

	switch {
	case len(obs) == 0:
		vs = append(vs, violation(AreaTickers, symbol, KindTickerMissing,
			"no ticker served for %s in %d polls", symbol, misses))
	case ev.Valid < spec.MinTickers:
		vs = append(vs, violation(AreaTickers, symbol, KindTickerTooFew,
			"%d distinct valid observations in the window, want at least %d", ev.Valid, spec.MinTickers))
	}
	// A venue whose change is not verified serves none (issue #31), so
	// none is missing.
	if len(obs) > 0 && !hasChange && ccxtutil.HasChange24h(spec.Exchange) {
		vs = append(vs, violation(AreaTickers, symbol, KindChangeMissing,
			"no change_24h served in %d readings", len(obs)))
	}
	ev.OK = len(vs) == 0
	return ev, vs
}

func evaluateFunding(spec Spec, symbol string, obs []FundingObs, misses int) (FundingEvidence, []Violation) {
	ev := FundingEvidence{Symbol: symbol, Polls: len(obs), Missing: misses}
	var vs []Violation
	for i, o := range obs {
		if i == len(obs)-1 {
			last := o
			ev.Last = &last
		}
		if ovs := CheckFunding(spec, o); len(ovs) > 0 {
			ev.Invalid++
			vs = append(vs, ovs...)
		}
	}
	if len(obs) == 0 {
		vs = append(vs, violation(AreaFunding, symbol, KindFundingMissing,
			"no funding rate served for %s in %d polls", symbol, misses))
	}
	ev.OK = len(vs) == 0
	return ev, vs
}

var areaOrder = map[string]int{AreaStack: 0, AreaMarkets: 1, AreaTickers: 2, AreaFunding: 3, AreaHistory: 4, AreaReadback: 5, AreaOpportunities: 6}

// mergeViolations folds identical (area, symbol, kind) violations into one
// carrying the first example and the total count, in a stable order.
func mergeViolations(all []Violation) []Violation {
	type key struct{ area, symbol, kind string }
	idx := map[key]int{}
	var out []Violation
	for _, v := range all {
		if v.Count == 0 {
			v.Count = 1
		}
		k := key{v.Area, v.Symbol, v.Kind}
		if i, ok := idx[k]; ok {
			out[i].Count += v.Count
			continue
		}
		idx[k] = len(out)
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if areaOrder[a.Area] != areaOrder[b.Area] {
			return areaOrder[a.Area] < areaOrder[b.Area]
		}
		if a.Symbol != b.Symbol {
			return a.Symbol < b.Symbol
		}
		return a.Kind < b.Kind
	})
	return out
}
