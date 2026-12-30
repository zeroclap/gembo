// Package riskwatch decides when a user is told that a leg is close to
// liquidation, or that it cannot be judged (issue #360, phase 2 of #348). It
// reads nothing and sends nothing: the caller judges the leg with marginrisk,
// gives Step what it saw, and tells the user what Step says.
//
// A leg is told about once at each level it goes under: its warn level, its
// urgent level and half of the urgent level. It is not told again while it stays
// there or moves back and forth between them: only worse is news. It is told
// clear once it has been a tenth above its warn level for ClearFor, and then the
// next time under a level is news again. A leg that cannot be judged for
// UnknownGrace is told so, once, and is never taken for one that is clear.
//
// Levels are those the user set for a leg at up to 2x. A leg at more than that
// starts about 1/leverage from liquidation, so its levels are smaller in
// proportion; a leg on cross margin keeps them, since its distance depends on the
// whole account.
package riskwatch

import (
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// UnknownGrace is how long a leg cannot be judged before the user is told.
	// The figures are read about every 15 s and count as old after a minute, so
	// a leg that has just opened or one missed read is not told about.
	UnknownGrace = 2 * time.Minute
	// ClearFor is how long a leg has to stay clear, or judged, before it is said
	// to be, so that one that moves around a level is not told about each time.
	ClearFor = 5 * time.Minute
)

// The levels a leg can be told about, the worse the higher.
const (
	LevelWarn   = 1
	LevelUrgent = 2
	LevelHalf   = 3
)

var (
	two      = decimal.NewFromInt(2)
	clearBy  = decimal.RequireFromString("1.1")
	mostAway = decimal.NewFromInt(95)
)

// Observation is what is seen of one leg now.
type Observation struct {
	// Risk is how far it is from liquidation, as marginrisk judged it.
	Risk domain.LegRisk
	// NoneToState is that the venue states no liquidation price because there is
	// none to state: a long leg at 1x on margin of its own. It is not told as one
	// that cannot be judged.
	NoneToState bool
	// Leverage is what the position was opened with, and Cross that the leg is on
	// cross margin.
	Leverage int
	Cross    bool
}

// Kind is what is to be told of a leg.
type Kind int

// What can be told.
const (
	// Near is that the leg went under a level.
	Near Kind = iota + 1
	// Clear is that it is well above its warn level again.
	Clear
	// Unknown is that it cannot be judged.
	Unknown
	// Known is that one that could not be judged can be again.
	Known
)

// Said is one thing to tell the user of a leg.
type Said struct {
	Kind Kind
	// Level is the level the leg went under (Near).
	Level int
	// LevelPct is the distance of that level, or the warn level the leg is clear
	// of (Clear).
	LevelPct decimal.Decimal
	// WarnPct is the leg's warn level, for Near.
	WarnPct decimal.Decimal
	// Key names this telling, so that it is stored once.
	Key string
}

// LevelsFor is the levels of a leg: the user's, smaller in proportion for a leg
// at more than 2x on margin of its own.
func LevelsFor(l domain.LiquidationLevels, leverage int, cross bool) domain.LiquidationLevels {
	if cross || leverage <= 2 {
		return l
	}
	lever := decimal.NewFromInt(int64(leverage))
	return domain.LiquidationLevels{
		WarnPct:   l.WarnPct.Mul(two).DivRound(lever, 2),
		UrgentPct: l.UrgentPct.Mul(two).DivRound(lever, 2),
	}
}

// TopUpPct is the distance that a top-up is suggested to bring a leg to: just
// over the one at which it is told clear, in whole percent.
func TopUpPct(warnPct decimal.Decimal) decimal.Decimal {
	return decimal.Min(warnPct.Mul(clearBy).Ceil().Add(two), mostAway)
}

// Step is what a leg's watch becomes after it was seen as o at now, and what is
// to be told of it. levels are the user's. w is not changed.
func Step(w domain.LegWatch, o Observation, levels domain.LiquidationLevels, now time.Time) (domain.LegWatch, []Said) {
	var said []Said
	l := LevelsFor(levels, o.Leverage, o.Cross)

	if o.Risk.Unknown != "" && !o.NoneToState {
		// Not judged, so not seen to be clear either.
		w.KnownSince, w.ClearSince = nil, nil
		switch {
		case w.UnknownSince == nil:
			w.UnknownSince = &now
		case !w.UnknownTold && now.Sub(*w.UnknownSince) >= UnknownGrace:
			w.UnknownTold = true
			said = append(said, Said{Kind: Unknown, Key: key("riskunknown", w, w.UnknownSince.UnixMicro())})
		}
		return w, said
	}

	switch {
	case !w.UnknownTold:
		w.UnknownSince = nil
	case w.KnownSince == nil:
		w.KnownSince = &now
	case now.Sub(*w.KnownSince) >= ClearFor:
		since := int64(0)
		if w.UnknownSince != nil {
			since = w.UnknownSince.UnixMicro()
		}
		said = append(said, Said{Kind: Known, Key: key("riskknown", w, since)})
		w.UnknownTold, w.UnknownSince, w.KnownSince = false, nil, nil
	}

	if !o.Risk.DistancePct.Valid {
		// Nothing to compare: a leg that was told about stays so.
		w.ClearSince = nil
		return w, said
	}
	d := o.Risk.DistancePct.Decimal
	level, pct := levelOf(d, l)
	switch {
	case level > w.Level:
		if w.Level == 0 {
			w.Episode++
		}
		w.Level, w.ClearSince = level, nil
		said = append(said, Said{Kind: Near, Level: level, LevelPct: pct, WarnPct: l.WarnPct,
			Key: key("liq", w, int64(w.Episode), int64(level))})
	case w.Level == 0:
	case d.LessThan(l.WarnPct.Mul(clearBy)):
		w.ClearSince = nil
	case w.ClearSince == nil:
		w.ClearSince = &now
	case now.Sub(*w.ClearSince) >= ClearFor:
		said = append(said, Said{Kind: Clear, LevelPct: l.WarnPct, Key: key("liqclear", w, int64(w.Episode))})
		w.Level, w.ClearSince = 0, nil
	}
	return w, said
}

// levelOf is the worst level that d is at or under, and its distance.
func levelOf(d decimal.Decimal, l domain.LiquidationLevels) (int, decimal.Decimal) {
	half := l.UrgentPct.Div(two)
	switch {
	case d.LessThanOrEqual(half):
		return LevelHalf, half
	case d.LessThanOrEqual(l.UrgentPct):
		return LevelUrgent, l.UrgentPct
	case d.LessThanOrEqual(l.WarnPct):
		return LevelWarn, l.WarnPct
	}
	return 0, decimal.Zero
}

func key(what string, w domain.LegWatch, parts ...int64) string {
	k := what + ":" + w.PositionID + ":" + w.Leg
	for _, p := range parts {
		k += fmt.Sprintf(":%d", p)
	}
	return k
}

// Changed reports whether b differs from a, and so has to be stored.
func Changed(a, b domain.LegWatch) bool {
	same := func(x, y *time.Time) bool {
		return (x == nil && y == nil) || (x != nil && y != nil && x.Equal(*y))
	}
	return a.Level != b.Level || a.Episode != b.Episode || a.UnknownTold != b.UnknownTold ||
		!same(a.ClearSince, b.ClearSince) || !same(a.UnknownSince, b.UnknownSince) ||
		!same(a.KnownSince, b.KnownSince)
}
