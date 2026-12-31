package marginclose

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
)

func d(v string) decimal.Decimal { return decimal.RequireFromString(v) }

func TestDefaultsAndValidation(t *testing.T) {
	for leverage, want := range map[int]string{0: "8", 1: "8", 2: "8", 4: "4", 5: "3.2", 16: "1"} {
		if got := Default(leverage); !got.Equal(d(want)) {
			t.Errorf("Default(%d) = %s, want %s", leverage, got, want)
		}
		if err := Validate(Default(leverage)); err != nil {
			t.Errorf("Default(%d): %v", leverage, err)
		}
	}
	for _, level := range []string{"0", "-1", "90.01", "100"} {
		if Validate(d(level)) == nil {
			t.Errorf("%s was accepted", level)
		}
	}
}

func TestJudge(t *testing.T) {
	// A long leg liquidated at 40000: the level of 20% is reached at 50000.
	long := func(mark, quote string) marginrisk.Leg {
		return marginrisk.Leg{Side: "long", LiquidationPrice: d("40000"), MarkPrice: d(mark), Quote: d(quote)}
	}
	short := func(mark, quote string) marginrisk.Leg {
		return marginrisk.Leg{Side: "short", LiquidationPrice: d("60000"), MarkPrice: d(mark), Quote: d(quote)}
	}
	for name, tc := range map[string]struct {
		leg    marginrisk.Leg
		want   Standing
		byMark bool
	}{
		"far":                    {long("80000", "80000"), Clear, false},
		"at the level":           {long("50000", "0"), Due, true},
		"under it":               {long("45000", "45000"), Due, true},
		"past liquidation":       {long("39000", "0"), Due, true},
		"the quote alone":        {long("80000", "45000"), Due, false},
		"the mark, not quote":    {long("45000", "80000"), Due, true},
		"no mark, a quote":       {long("0", "45000"), Due, false},
		"short far":              {short("40000", "0"), Clear, false},
		"short under it":         {short("55000", "0"), Due, true},
		"short, the quote alone": {short("40000", "55000"), Due, false},
		"no price":               {long("0", "0"), Unknown, false},
		"no liquidation price":   {marginrisk.Leg{Side: "long", MarkPrice: d("100")}, Unknown, false},
	} {
		got := Judge(tc.leg, d("20"))
		if got.Standing != tc.want || got.ByMark != tc.byMark {
			t.Errorf("%s: standing %d by mark %v, want %d %v", name, got.Standing, got.ByMark, tc.want, tc.byMark)
		}
		if got.DistancePct.Valid != (tc.want != Unknown) {
			t.Errorf("%s: distance %v", name, got.DistancePct)
		}
	}
}

func TestStepTellsEachReasonOnceOfAnEpisode(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	var s domain.MarginCloseState
	step := func(after time.Duration, due bool, block domain.CloseBlock) bool {
		now = now.Add(after)
		next, tell := Step(s, due, block, now)
		s = next
		return tell
	}
	if !step(0, true, domain.CloseBlockOff) {
		t.Error("the first reason is not told")
	}
	if step(time.Second, true, domain.CloseBlockOff) {
		t.Error("told twice")
	}
	// A read that fails once is not told; one that goes on is.
	if step(time.Second, true, domain.CloseBlockUnreadable) {
		t.Error("an unreadable venue is told at once")
	}
	if !step(UnreadableGrace, true, domain.CloseBlockUnreadable) {
		t.Error("an unreadable venue is not told after its grace")
	}
	// Over its level for a while, and back: the episode goes on until ClearFor.
	step(time.Second, false, "")
	if step(ClearFor-time.Second, true, domain.CloseBlockOff) {
		t.Error("told again within the episode")
	}
	step(time.Second, false, "")
	step(ClearFor, false, "")
	if len(s.Told) != 0 {
		t.Errorf("told = %v after ClearFor", s.Told)
	}
	if !step(time.Second, true, domain.CloseBlockOff) {
		t.Error("not told in a new episode")
	}
	before := s
	if Changed(before, s) {
		t.Error("the same state is changed")
	}
	step(time.Second, true, domain.CloseBlockOneLeg)
	if !Changed(before, s) {
		t.Error("a new reason changes nothing")
	}
}
