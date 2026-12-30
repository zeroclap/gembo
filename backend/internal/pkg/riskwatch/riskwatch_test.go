package riskwatch

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func at(pct string) Observation {
	return Observation{Leverage: 1, Risk: domain.LegRisk{DistancePct: decimal.NewNullDecimal(dec(pct))}}
}

func unknown(why domain.LegRiskUnknown) Observation {
	return Observation{Leverage: 1, Risk: domain.LegRisk{Unknown: why}}
}

// run steps one leg through what is seen of it, each at so long after the start,
// and lists what was said.
type run struct {
	t      *testing.T
	w      domain.LegWatch
	levels domain.LiquidationLevels
}

func newRun(t *testing.T) *run {
	return &run{t: t, levels: domain.DefaultLiquidationLevels(), w: domain.LegWatch{PositionID: "p", UserID: "u", Leg: "long"}}
}

func (r *run) see(after time.Duration, o Observation, want ...string) []Said {
	r.t.Helper()
	before := r.w
	next, said := Step(r.w, o, r.levels, t0.Add(after))
	if before != r.w {
		r.t.Fatal("Step changed the watch it was given")
	}
	r.w = next
	var got []string
	for _, s := range said {
		got = append(got, s.Key)
	}
	if !slices.Equal(got, want) {
		r.t.Fatalf("at %s: said %v, want %v", after, got, want)
	}
	return said
}

func TestEachLevelIsSaidOnceAndOnlyWorseIsNews(t *testing.T) {
	r := newRun(t)
	r.see(0, at("40"))
	s := r.see(time.Second, at("29.9"), "liq:p:long:1:1")
	if s[0].Kind != Near || s[0].Level != LevelWarn || !s[0].LevelPct.Equal(dec("30")) || !s[0].WarnPct.Equal(dec("30")) {
		t.Fatalf("said %+v", s[0])
	}
	r.see(2*time.Second, at("29.9"))
	r.see(3*time.Second, at("31")) // over the level, but not clear of it
	r.see(4*time.Second, at("25"))
	s = r.see(5*time.Second, at("15"), "liq:p:long:1:2")
	if s[0].Level != LevelUrgent || !s[0].LevelPct.Equal(dec("15")) {
		t.Fatalf("said %+v", s[0])
	}
	r.see(6*time.Second, at("25")) // better is not news
	r.see(7*time.Second, at("14"))
	s = r.see(8*time.Second, at("7.5"), "liq:p:long:1:3")
	if s[0].Level != LevelHalf || !s[0].LevelPct.Equal(dec("7.5")) {
		t.Fatalf("said %+v", s[0])
	}
	r.see(9*time.Second, at("0"))
	r.see(10*time.Second, at("-1"))
}

func TestAFallPastLevelsSaysTheWorstOnly(t *testing.T) {
	r := newRun(t)
	s := r.see(0, at("10"), "liq:p:long:1:2")
	if s[0].Level != LevelUrgent {
		t.Fatalf("said %+v", s[0])
	}
}

func TestClearIsSaidAfterTheLegStaysClear(t *testing.T) {
	r := newRun(t)
	r.see(0, at("20"), "liq:p:long:1:1")
	r.see(time.Minute, at("33"))              // a tenth above: clear from now
	r.see(3*time.Minute, at("32.9"))          // not clear after all
	r.see(4*time.Minute, at("33"))            // clear from now again
	r.see(4*time.Minute+ClearFor-1, at("50")) // not long enough
	s := r.see(4*time.Minute+ClearFor, at("50"), "liqclear:p:long:1")
	if s[0].Kind != Clear || !s[0].LevelPct.Equal(dec("30")) {
		t.Fatalf("said %+v", s[0])
	}
	// The next time is news again, with its own key.
	r.see(time.Hour, at("29"), "liq:p:long:2:1")
}

func TestALegThatCannotBeJudgedIsNotClear(t *testing.T) {
	r := newRun(t)
	r.see(0, at("20"), "liq:p:long:1:1")
	r.see(time.Minute, at("50"))
	r.see(2*time.Minute, unknown(domain.LegRiskStale))
	r.see(3*time.Minute, at("50")) // clear from now, not from the first minute
	r.see(3*time.Minute+ClearFor-1, at("50"))
	r.see(3*time.Minute+ClearFor, at("50"), "liqclear:p:long:1")
}

func TestUnknownIsSaidAfterAGraceAndOnce(t *testing.T) {
	r := newRun(t)
	r.see(0, unknown(domain.LegRiskStale))
	r.see(UnknownGrace-1, unknown(domain.LegRiskStale))
	key := "riskunknown:p:long:" + decimal.NewFromInt(t0.UnixMicro()).String()
	s := r.see(UnknownGrace, unknown(domain.LegRiskNoPrice), key)
	if s[0].Kind != Unknown {
		t.Fatalf("said %+v", s[0])
	}
	r.see(time.Hour, unknown(domain.LegRiskStale))
	// Judged again for a moment is not yet news, and unknown again is not either.
	r.see(time.Hour+time.Minute, at("50"))
	r.see(time.Hour+2*time.Minute, unknown(domain.LegRiskStale))
	r.see(time.Hour+10*time.Minute, unknown(domain.LegRiskStale))
	r.see(2*time.Hour, at("50"))
	known := "riskknown:p:long:" + decimal.NewFromInt(t0.UnixMicro()).String()
	s = r.see(2*time.Hour+ClearFor, at("50"), known)
	if s[0].Kind != Known {
		t.Fatalf("said %+v", s[0])
	}
	// A later time unknown is another one.
	r.see(3*time.Hour, unknown(domain.LegRiskStale))
	later := "riskunknown:p:long:" + decimal.NewFromInt(t0.Add(3*time.Hour).UnixMicro()).String()
	r.see(3*time.Hour+UnknownGrace, unknown(domain.LegRiskStale), later)
}

func TestABriefUnknownIsNotSaid(t *testing.T) {
	r := newRun(t)
	r.see(0, unknown(domain.LegRiskNeverRead))
	r.see(time.Minute, at("50"))
	// The grace starts again.
	r.see(2*time.Minute, unknown(domain.LegRiskStale))
	r.see(2*time.Minute+UnknownGrace-1, unknown(domain.LegRiskStale))
}

func TestALegNearAndUnjudgedSaysBoth(t *testing.T) {
	r := newRun(t)
	r.see(0, at("20"), "liq:p:long:1:1")
	r.see(time.Minute, unknown(domain.LegRiskStale))
	r.see(time.Minute+UnknownGrace, unknown(domain.LegRiskStale),
		"riskunknown:p:long:"+decimal.NewFromInt(t0.Add(time.Minute).UnixMicro()).String())
	// It comes back worse: the level is told at once.
	r.see(10*time.Minute, at("5"), "liq:p:long:1:3")
}

func TestNoLiquidationPriceToStateIsNotUnknown(t *testing.T) {
	r := newRun(t)
	none := unknown(domain.LegRiskNoLiquidationPrice)
	none.NoneToState = true
	r.see(0, none)
	r.see(time.Hour, none)
	if r.w.UnknownSince != nil || r.w.UnknownTold {
		t.Fatalf("watch %+v", r.w)
	}
	// Stale is told, and a fresh read that states none is judged again.
	r.see(2*time.Hour, unknown(domain.LegRiskStale))
	r.see(2*time.Hour+UnknownGrace, unknown(domain.LegRiskStale),
		"riskunknown:p:long:"+decimal.NewFromInt(t0.Add(2*time.Hour).UnixMicro()).String())
	r.see(3*time.Hour, none)
	r.see(3*time.Hour+ClearFor, none,
		"riskknown:p:long:"+decimal.NewFromInt(t0.Add(2*time.Hour).UnixMicro()).String())
}

// A leg whose venue states none where one is to be expected is unknown.
func TestNoLiquidationPriceWhereOneIsExpectedIsUnknown(t *testing.T) {
	r := newRun(t)
	r.see(0, unknown(domain.LegRiskNoLiquidationPrice))
	r.see(UnknownGrace, unknown(domain.LegRiskNoLiquidationPrice),
		"riskunknown:p:long:"+decimal.NewFromInt(t0.UnixMicro()).String())
}

func TestLevelsShrinkAboveTwice(t *testing.T) {
	l := domain.DefaultLiquidationLevels()
	for _, c := range []struct {
		leverage     int
		cross        bool
		warn, urgent string
	}{
		{0, false, "30", "15"}, {1, false, "30", "15"}, {2, false, "30", "15"}, {3, false, "20", "10"},
		{5, false, "12", "6"}, {20, false, "3", "1.5"}, {10, true, "30", "15"},
	} {
		got := LevelsFor(l, c.leverage, c.cross)
		if !got.WarnPct.Equal(dec(c.warn)) || !got.UrgentPct.Equal(dec(c.urgent)) {
			t.Errorf("leverage %d cross %v: %s/%s, want %s/%s", c.leverage, c.cross, got.WarnPct, got.UrgentPct,
				c.warn, c.urgent)
		}
	}
	// A 5x leg that just opened, about 19% away, is not near.
	r := newRun(t)
	o := at("19")
	o.Leverage = 5
	r.see(0, o)
	o = at("11")
	o.Leverage = 5
	r.see(time.Second, o, "liq:p:long:1:1")
}

func TestATopUpGoesPastWhereTheLegIsClear(t *testing.T) {
	for warn, want := range map[string]string{"30": "35", "12": "16", "6": "9", "90": "95"} {
		got := TopUpPct(dec(warn))
		if !got.Equal(dec(want)) {
			t.Errorf("warn %s: top up to %s, want %s", warn, got, want)
		}
		if w := dec(warn); w.LessThan(dec("80")) && got.LessThan(w.Mul(clearBy)) {
			t.Errorf("warn %s: %s does not clear it", warn, got)
		}
	}
}

func TestChanged(t *testing.T) {
	a := domain.LegWatch{ClearSince: &t0}
	other := t0
	if Changed(a, domain.LegWatch{ClearSince: &other}) {
		t.Error("the same time at another address is no change")
	}
	for name, b := range map[string]domain.LegWatch{
		"level": {Level: 1, ClearSince: &t0}, "episode": {Episode: 1, ClearSince: &t0},
		"clear": {}, "unknown": {ClearSince: &t0, UnknownSince: &t0}, "told": {ClearSince: &t0, UnknownTold: true},
		"known": {ClearSince: &t0, KnownSince: &t0},
	} {
		if !Changed(a, b) {
			t.Errorf("%s: not seen", name)
		}
	}
}

func TestLevelsAreValidated(t *testing.T) {
	levels := func(warn, urgent string) domain.LiquidationLevels {
		return domain.LiquidationLevels{WarnPct: dec(warn), UrgentPct: dec(urgent)}
	}
	for _, ok := range []domain.LiquidationLevels{domain.DefaultLiquidationLevels(), levels("90", "90"), levels("1", "0.5")} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range []domain.LiquidationLevels{
		levels("30", "0"), levels("30", "-1"), levels("15", "30"), levels("91", "15"), levels("0", "0"),
	} {
		if bad.Validate() == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
