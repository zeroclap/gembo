package domain

import (
	"errors"
	"time"

	"github.com/shopspring/decimal"
)

// Liquidation warnings (issue #360, phase 2 of #348): position-manager tells a
// user when a leg of theirs gets close to liquidation. It only tells: nothing
// sends an order or moves margin because of it.

// LiquidationLevels are the distances to liquidation, in percent, at which a user is
// told about a leg. They are those of a leg at up to 2x, and of a leg on cross
// margin; those of a leg at more than 2x are smaller in proportion
// (internal/pkg/riskwatch).
type LiquidationLevels struct {
	// WarnPct is the distance at which a leg is told about first.
	WarnPct decimal.Decimal `json:"warn_pct"`
	// UrgentPct is the distance at which it is told about again, as urgent, and
	// once more at half of it. It is WarnPct at most.
	UrgentPct decimal.Decimal `json:"urgent_pct"`
}

// LiquidationLevelSettings are a user's levels as the API serves them. Default is that
// the user has set none, so these are the ones everyone starts with.
type LiquidationLevelSettings struct {
	LiquidationLevels
	Default bool `json:"default"`
}

// maxLiquidationLevel is the highest level there can be: a leg is told it is clear at a
// tenth above its level, which stays under 100.
var maxLiquidationLevel = decimal.NewFromInt(90)

// DefaultLiquidationLevels are the levels of a user who has set none: warn at 30%,
// urgent at 15%, from the measurement of the phase before (issue #352).
func DefaultLiquidationLevels() LiquidationLevels {
	return LiquidationLevels{WarnPct: decimal.NewFromInt(30), UrgentPct: decimal.NewFromInt(15)}
}

// Validate refuses levels that could never work.
func (l LiquidationLevels) Validate() error {
	switch {
	case !l.UrgentPct.IsPositive():
		return errors.New("urgent_pct must be over 0")
	case l.UrgentPct.GreaterThan(l.WarnPct):
		return errors.New("urgent_pct must not be over warn_pct")
	case l.WarnPct.GreaterThan(maxLiquidationLevel):
		return errors.New("warn_pct must not be over " + maxLiquidationLevel.String())
	}
	return nil
}

// LegWatch is what the risk watcher remembers of one leg of a position, so that
// it says a thing once, also after a restart.
type LegWatch struct {
	PositionID string
	UserID     string
	Leg        string // "long" or "short"
	// Level is the worst level the leg has been told about since it was last
	// clear: 0 none, 1 warn, 2 urgent, 3 half of urgent.
	Level int
	// Episode counts the times the leg has gone under its warn level. It is in
	// the dedupe keys, so that a new time is news.
	Episode int
	// ClearSince is since when a told leg has been clear of its warn level.
	ClearSince *time.Time
	// UnknownSince is since when the leg cannot be judged, UnknownTold that the
	// user was told so, and KnownSince since when a leg told unknown can be
	// judged again.
	UnknownSince *time.Time
	UnknownTold  bool
	KnownSince   *time.Time
}
