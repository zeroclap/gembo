// Package marginclose decides when a pair is closed before a venue takes one of
// its legs, and when the user hears that it could not be (issue #379, phase 4 of
// #348). It reads nothing and sends nothing: position-manager judges the legs,
// asks the venues and the order guard, and gives this package what it learned.
//
// A position opts in with a distance to liquidation. A leg at or under it, judged
// on the venue's figures read now, closes both legs. A figure that is not known
// never does.
package marginclose

import (
	"errors"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/episode"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
)

const (
	// ConfirmFor is how long a leg that only a quote puts at its level has to be
	// seen there before it closes anything, so that one odd quote does not. A
	// venue liquidates on its mark, which needs no second look.
	ConfirmFor = 3 * time.Second
	// TransferGrace is how long a margin transfer that is under way on a leg is
	// waited for: it may be what puts the leg out of reach.
	TransferGrace = 20 * time.Second
	// UnreadableGrace is how long a venue cannot be read before the user is told,
	// so that one missed read is not. It is shorter than a top-up's: a leg at this
	// level has little time.
	UnreadableGrace = 30 * time.Second
	// ClearFor is how long a leg has to stay over its level before an episode
	// ends.
	ClearFor = 5 * time.Minute
)

var (
	two          = decimal.NewFromInt(2)
	defaultLevel = decimal.NewFromInt(8)
	// maxLevel is the furthest a position can be set to close at: a leg's distance
	// stays under 100.
	maxLevel = decimal.NewFromInt(90)

	told = episode.Rule[domain.CloseBlock]{
		ClearFor: ClearFor, Graced: domain.CloseBlockUnreadable, Grace: UnreadableGrace,
	}
)

// Default is the level of a position that names none: 8% at up to 2x, smaller in
// proportion above, since such a leg starts about 1/leverage from liquidation.
func Default(leverage int) decimal.Decimal {
	if leverage <= 2 {
		return defaultLevel
	}
	return defaultLevel.Mul(two).DivRound(decimal.NewFromInt(int64(leverage)), 2)
}

// Validate refuses a level that could never work.
func Validate(level decimal.Decimal) error {
	switch {
	case !level.IsPositive():
		return errors.New("close_pct must be over 0")
	case level.GreaterThan(maxLevel):
		return errors.New("close_pct must not be over " + maxLevel.String())
	}
	return nil
}

// Standing is how a leg stands against its position's level.
type Standing int

const (
	// Unknown is a leg whose distance to liquidation cannot be told. It closes
	// nothing and clears nothing.
	Unknown Standing = iota
	// Clear is a leg further from liquidation than the level.
	Clear
	// Due is a leg at or under it.
	Due
)

// Judgment is how a leg stands.
type Judgment struct {
	Standing Standing
	// ByMark is that the venue's own mark puts the leg at the level, so that no
	// second look is needed.
	ByMark bool
	// DistancePct is how far the leg is from liquidation, null when unknown.
	DistancePct decimal.NullDecimal
}

// Judge says how leg stands against level. The price it is judged at is the
// venue's mark or the quote on the leg, whichever is nearer liquidation
// (marginrisk). The figures' age is not looked at: the caller reads them now, or
// uses the answer only to decide that they are to be read.
func Judge(leg marginrisk.Leg, level decimal.Decimal) Judgment {
	price := leg.Price()
	if !price.Valid || !leg.LiquidationPrice.IsPositive() {
		return Judgment{}
	}
	d := marginrisk.DistanceTo(leg.Side, price.Decimal, leg.LiquidationPrice)
	j := Judgment{Standing: Clear, DistancePct: decimal.NewNullDecimal(d)}
	if d.GreaterThan(level) {
		return j
	}
	j.Standing = Due
	j.ByMark = leg.MarkPrice.IsPositive() &&
		marginrisk.DistanceTo(leg.Side, leg.MarkPrice, leg.LiquidationPrice).LessThanOrEqual(level)
	return j
}

// Step is what is remembered of a leg after it was seen at now, and whether the
// user is to be told of block. due is that the leg is at its level, and block why
// the position is not being closed, "" when nothing stands in the way. A leg
// whose distance is not known is not observed at all.
func Step(s domain.MarginCloseState, due bool, block domain.CloseBlock, now time.Time) (domain.MarginCloseState, bool) {
	e, tell := told.Step(episodeOf(s), due, block, now)
	s.Reason, s.Since, s.Told, s.ClearSince = e.Reason, e.Since, e.Told, e.ClearSince
	return s, tell
}

// Changed reports whether b differs from a, and so has to be stored.
func Changed(a, b domain.MarginCloseState) bool { return episode.Changed(episodeOf(a), episodeOf(b)) }

func episodeOf(s domain.MarginCloseState) episode.Episode[domain.CloseBlock] {
	return episode.Episode[domain.CloseBlock]{Reason: s.Reason, Since: s.Since, Told: s.Told, ClearSince: s.ClearSince}
}
