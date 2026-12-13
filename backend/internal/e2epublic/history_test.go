package e2epublic

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// goodHistory is a week of 8 h settlements of symbol up to t0.
func goodHistory(spec Spec, symbol string) HistoryObs {
	o := HistoryObs{Since: t0.Add(-historyWindow), Until: t0}
	for at := o.Since; !at.After(o.Until); at = at.Add(8 * time.Hour) {
		o.Rows = append(o.Rows, domain.FundingSettlement{
			ExchangeID: spec.Exchange, Symbol: symbol, SettledAt: at.Truncate(time.Second),
			Rate: decimal.RequireFromString("0.0001"),
		})
	}
	return o
}

func TestCheckHistory(t *testing.T) {
	spec := testSpec()
	const symbol = "BTC/USDT:USDT"
	if vs := CheckHistory(spec, symbol, goodHistory(spec, symbol)); len(vs) != 0 {
		t.Fatalf("a whole history: %+v", vs)
	}

	for name, tt := range map[string]struct {
		want   string
		doctor func(*HistoryObs)
	}{
		"the call failed": {KindHistoryError, func(o *HistoryObs) { o.Err = "venue down" }},
		"nothing":         {KindHistoryMissing, func(o *HistoryObs) { o.Rows = nil }},
		"another symbol":  {KindIdentity, func(o *HistoryObs) { o.Rows[3].Symbol = "ETH/USDT:USDT" }},
		"another venue":   {KindIdentity, func(o *HistoryObs) { o.Rows[3].ExchangeID = "okx" }},
		"milliseconds":    {KindHistoryWindow, func(o *HistoryObs) { o.Rows[3].SettledAt = o.Rows[3].SettledAt.Add(time.Millisecond) }},
		"before since":    {KindHistoryWindow, func(o *HistoryObs) { o.Rows[0].SettledAt = o.Since.Add(-time.Hour).Truncate(time.Second) }},
		"newest first":    {KindHistoryOrder, func(o *HistoryObs) { slices.Reverse(o.Rows) }},
		"twice":           {KindHistoryOrder, func(o *HistoryObs) { o.Rows = slices.Insert(o.Rows, 1, o.Rows[0]) }},
		"rate off scale":  {KindRateOutOfBounds, func(o *HistoryObs) { o.Rows[3].Rate = decimal.NewFromInt(1) }},
		"a hole":          {KindHistoryGap, func(o *HistoryObs) { o.Rows = slices.Delete(o.Rows, 3, 4) }},
		"cut at start":    {KindHistoryGap, func(o *HistoryObs) { o.Rows = o.Rows[2:] }},
		"cut at end":      {KindHistoryGap, func(o *HistoryObs) { o.Rows = o.Rows[:len(o.Rows)-2] }},
	} {
		o := goodHistory(spec, symbol)
		tt.doctor(&o)
		if vs := CheckHistory(spec, symbol, o); !hasKind(vs, tt.want) {
			t.Errorf("%s: want %s, got %v", name, tt.want, kinds(vs))
		}
	}
}

func TestCheckAllHistory(t *testing.T) {
	spec := testSpec()
	symbols := map[string]HistoryObs{}
	for _, s := range spec.Symbols {
		symbols[s] = goodHistory(spec, s)
	}
	// Every contract's call over the last day of the symbols' week, ordered by
	// time and then symbol.
	good := func() HistoryObs {
		all := HistoryObs{Since: t0.Add(-allHistoryWindow), Until: t0}
		for i := range symbols[spec.Symbols[0]].Rows {
			for _, s := range spec.Symbols {
				if row := symbols[s].Rows[i]; !row.SettledAt.Before(all.Since) {
					all.Rows = append(all.Rows, row)
				}
			}
		}
		return all
	}
	if vs := checkAllHistory(spec, good(), symbols); len(vs) != 0 {
		t.Fatalf("agreeing calls: %+v", vs)
	}

	for name, tt := range map[string]struct {
		want   string
		doctor func(*HistoryObs)
	}{
		"the call failed": {KindHistoryError, func(o *HistoryObs) { o.Err = "venue down" }},
		"out of order":    {KindHistoryOrder, func(o *HistoryObs) { slices.Reverse(o.Rows) }},
		"twice":           {KindHistoryOrder, func(o *HistoryObs) { o.Rows = slices.Insert(o.Rows, 1, o.Rows[0]) }},
		"a symbol absent": {KindHistoryMissing, func(o *HistoryObs) {
			o.Rows = slices.DeleteFunc(o.Rows, func(r domain.FundingSettlement) bool { return r.Symbol == spec.Symbols[0] })
		}},
		"a row lost":   {KindHistoryDiffers, func(o *HistoryObs) { o.Rows = o.Rows[1:] }},
		"another rate": {KindHistoryDiffers, func(o *HistoryObs) { o.Rows[0].Rate = decimal.RequireFromString("0.0002") }},
	} {
		o := good()
		tt.doctor(&o)
		if vs := checkAllHistory(spec, o, symbols); !hasKind(vs, tt.want) {
			t.Errorf("%s: want %s, got %v", name, tt.want, kinds(vs))
		}
	}
}

// Skipping the check is never a pass: a venue whose history Gembo reads must
// have been read, and one whose history it does not read is not judged.
func TestEvaluateRequiresHistory(t *testing.T) {
	spec := testSpec()
	d := goodData(spec)
	d.History = HistoryData{}
	if rep := Evaluate(spec, d); !hasKind(rep.Violations, KindHistoryMissing) {
		t.Errorf("unread history passed: %v", kinds(rep.Violations))
	}

	spec.Exchange = "htx"
	if evidence, vs := evaluateHistory(spec, HistoryData{}); evidence != nil || vs != nil {
		t.Errorf("a venue without history was judged: %v %v", evidence, vs)
	}
}
