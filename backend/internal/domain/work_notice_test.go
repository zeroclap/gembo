package domain

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestSummarizeWork(t *testing.T) {
	d := decimal.RequireFromString
	o := &WorkOrder{
		Entry: &EntryTerms{Rules: []Rule{{Conditions: []Condition{{Figure: FigureSpread, Op: OpAbove, Limit: d("0.1")}}}}},
		Exit: &ExitTerms{Rules: []Rule{
			{Conditions: []Condition{{Figure: FigureSpread, Op: OpAtMost, Limit: d("0")}}},
			{Conditions: []Condition{{Figure: FigureFundingAPR, Op: OpBelow, Limit: d("2")}}},
		}},
		Progress: WorkProgress{
			EntryBaseQty: d("2"), EntryLongValue: d("200"), EntryShortValue: d("202"), EntryChunks: 2, EntryRule: 1,
			ExitBaseQty: d("1"), ExitLongValue: d("100"), ExitShortValue: d("100"), ExitChunks: 1, ExitRule: 2,
			ExitTrigger: ChunkByRule,
		},
		Baseline: WorkBaseline{FundingAPRAtFill: decimal.NewNullDecimal(d("9"))},
	}

	in := SummarizeWork(o, WorkEntry)
	if !in.BaseQty.Equal(d("2")) || in.Chunks != 2 || !in.SpreadPct.Valid || in.Rule != 1 || in.RuleText != "spread > 0.1" ||
		!in.FundingAPRPct.Decimal.Equal(d("9")) || in.Trigger != "" {
		t.Errorf("entry: %+v", in)
	}
	out := SummarizeWork(o, WorkExit)
	if !out.BaseQty.Equal(d("1")) || out.Chunks != 1 || !out.SpreadPct.Decimal.IsZero() || out.Rule != 2 ||
		out.RuleText != "funding_apr < 2" || out.Trigger != ChunkByRule || out.FundingAPRPct.Valid {
		t.Errorf("exit: %+v", out)
	}

	// A stop-loss that closed the rest names no rule.
	o.Progress.ExitTrigger = ChunkByStopLoss
	if s := SummarizeWork(o, WorkExit); s.Rule != 0 || s.RuleText != "" || s.Trigger != ChunkByStopLoss {
		t.Errorf("stop-loss: %+v", s)
	}
	// Nothing filled, and terms that no longer have the rule.
	empty := &WorkOrder{Progress: WorkProgress{EntryRule: 3}}
	if s := SummarizeWork(empty, WorkEntry); s.SpreadPct.Valid || s.Rule != 0 || !s.BaseQty.IsZero() {
		t.Errorf("empty: %+v", s)
	}
}

func TestRuleWarningDistances(t *testing.T) {
	d := func(s string) decimal.NullDecimal { return decimal.NewNullDecimal(decimal.RequireFromString(s)) }
	for name, tt := range map[string]struct {
		in    RuleWarningDistances
		valid bool
		any   bool
	}{
		"none":           {RuleWarningDistances{}, true, false},
		"funding":        {RuleWarningDistances{FundingAPRPct: d("5")}, true, true},
		"the most":       {RuleWarningDistances{FundingAPRPct: d("1000"), SpreadPct: d("100")}, true, true},
		"zero funding":   {RuleWarningDistances{FundingAPRPct: d("0")}, false, true},
		"negative":       {RuleWarningDistances{SpreadPct: d("-1")}, false, true},
		"too far":        {RuleWarningDistances{FundingAPRPct: d("1001")}, false, true},
		"spread too far": {RuleWarningDistances{SpreadPct: d("100.1")}, false, true},
	} {
		if err := tt.in.Validate(); (err == nil) != tt.valid {
			t.Errorf("%s: %v", name, err)
		}
		if tt.in.Any() != tt.any {
			t.Errorf("%s: any %v", name, tt.in.Any())
		}
	}
}
