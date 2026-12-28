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

// Hyperliquid settles every hour, so two settlements missing are a hole there
// that 8 h venues' limit would let through (issue #246).
func TestCheckHistoryOfAnHourlyVenue(t *testing.T) {
	spec := testSpec()
	spec.Exchange = "hyperliquid"
	const symbol = "BTC/USDC:USDC"
	hourly := func() HistoryObs {
		o := HistoryObs{Since: t0.Add(-historyWindow), Until: t0}
		for at := o.Since; !at.After(o.Until); at = at.Add(time.Hour) {
			o.Rows = append(o.Rows, domain.FundingSettlement{
				ExchangeID: spec.Exchange, Symbol: symbol, SettledAt: at.Truncate(time.Second),
				Rate: decimal.RequireFromString("0.0001"),
			})
		}
		return o
	}
	if vs := CheckHistory(spec, symbol, hourly()); len(vs) != 0 {
		t.Fatalf("a whole history: %+v", vs)
	}
	o := hourly()
	o.Rows = slices.Delete(o.Rows, 3, 5)
	if vs := CheckHistory(spec, symbol, o); !hasKind(vs, KindHistoryGap) {
		t.Errorf("two hours missing: want %s, got %v", KindHistoryGap, kinds(vs))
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

	spec.Exchange = "nosuch"
	if evidence, vs := evaluateHistory(spec, HistoryData{}); evidence != nil || vs != nil {
		t.Errorf("a venue without history was judged: %v %v", evidence, vs)
	}
}

// goodStored is what a collector stores of goodHistory: the week and a margin.
func goodStored(spec Spec, symbol string) StoredObs {
	rows := goodHistory(spec, symbol).Rows
	older := rows[0]
	older.SettledAt = older.SettledAt.Add(-8 * time.Hour)
	rows = append([]domain.FundingSettlement{older}, rows...)
	return StoredObs{
		Coverage: domain.FundingCoverage{
			ExchangeID: spec.Exchange, Symbol: symbol, From: t0.Add(-historyWindow - 8*time.Hour), Through: t0,
		},
		Rows: rows,
	}
}

// What the collector stored is judged as strictly as what the venue returned.
func TestEvaluateStoredHistory(t *testing.T) {
	spec := testSpec()
	const symbol = "BTC/USDT:USDT"
	good := func(replay bool) (StoredHistory, HistoryData) {
		d := goodData(spec)
		d.Stored.Replay = replay
		return d.Stored, d.History
	}
	for _, replay := range []bool{false, true} {
		stored, read := good(replay)
		if evidence, vs := evaluateStored(spec, stored, read); len(vs) != 0 || len(evidence) != 2 {
			t.Fatalf("replay=%v: a good store: %+v %+v", replay, evidence, vs)
		}
	}

	edit := func(change func(*StoredObs)) func(*StoredHistory) {
		return func(s *StoredHistory) {
			obs := s.Symbols[symbol]
			change(&obs)
			s.Symbols[symbol] = obs
		}
	}
	for name, tt := range map[string]struct {
		replay bool
		want   string
		doctor func(*StoredHistory)
	}{
		"could not be read":     {false, KindHistoryError, func(s *StoredHistory) { s.Err = "redis down" }},
		"no health row":         {false, KindHistoryStatus, func(s *StoredHistory) { s.Status = nil }},
		"collector silent":      {false, KindHistoryStatus, func(s *StoredHistory) { s.Status.Reported = false }},
		"replay incomplete":     {true, KindHistoryStatus, func(s *StoredHistory) { s.Status.Complete, s.Status.Pending = 1, 1 }},
		"nothing stored":        {false, KindHistoryNotStored, edit(func(o *StoredObs) { *o = StoredObs{} })},
		"the last read failed":  {false, KindHistoryError, edit(func(o *StoredObs) { o.Coverage.LastError = "refused" })},
		"less than the window":  {false, KindHistoryWindow, edit(func(o *StoredObs) { o.Coverage.From = t0.Add(-24 * time.Hour) })},
		"a hole":                {false, KindHistoryGap, edit(func(o *StoredObs) { o.Rows = slices.Delete(o.Rows, 4, 5) })},
		"another rate":          {false, KindHistoryDiffers, edit(func(o *StoredObs) { o.Rows[5].Rate = decimal.RequireFromString("0.0002") })},
		"moved, live":           {false, KindHistoryDiffers, edit(func(o *StoredObs) { o.Rows[5].SettledAt = o.Rows[5].SettledAt.Add(time.Second) })},
		"moved too far, replay": {true, KindHistoryDiffers, edit(func(o *StoredObs) { o.Rows[5].SettledAt = o.Rows[5].SettledAt.Add(time.Hour) })},
	} {
		stored, read := good(tt.replay)
		tt.doctor(&stored)
		if _, vs := evaluateStored(spec, stored, read); !hasKind(vs, tt.want) {
			t.Errorf("%s: want %s, got %v", name, tt.want, kinds(vs))
		}
	}

	// A replay places a settlement a few seconds apart in each process, and a
	// live venue may hold more contracts than were read yet.
	stored, read := good(true)
	edit(func(o *StoredObs) { o.Rows[5].SettledAt = o.Rows[5].SettledAt.Add(5 * time.Second) })(&stored)
	if _, vs := evaluateStored(spec, stored, read); len(vs) != 0 {
		t.Errorf("replay shift: %+v", vs)
	}
	stored, read = good(false)
	stored.Status.Complete, stored.Status.Pending = 1, 1
	if _, vs := evaluateStored(spec, stored, read); len(vs) != 0 {
		t.Errorf("a live venue still backfilling: %+v", vs)
	}

	spec.Exchange = "nosuch"
	if evidence, vs := evaluateStored(spec, StoredHistory{}, HistoryData{}); evidence != nil || vs != nil {
		t.Errorf("a venue without history was judged: %v %v", evidence, vs)
	}
}
