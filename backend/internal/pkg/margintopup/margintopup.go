// Package margintopup decides what an automatic margin top-up adds and when the
// user hears that nothing could be added (issue #377, phase 3 of #348). It
// reads nothing and sends nothing: position-manager judges the leg, asks the
// venue and the order guard, and gives this package what it learned.
//
// A position opts in with two distances to liquidation: a leg under the trigger
// is topped up towards the target. An amount is what is expected to put the leg
// at its target (marginrisk), held to the caps of the guard and to what the
// account holds free over the reserve.
//
// Why a leg was given nothing is told once for each reason of an episode. An
// episode ends once the leg has stayed at or over its trigger for ClearFor.
package margintopup

import (
	"errors"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// Cooldown is how long after a transfer on a leg has ended before another is
	// made, so that the venue's figures show the first.
	Cooldown = 30 * time.Second
	// FailedBackoff is the wait after an automatic top-up that failed. It doubles
	// with each failure in a row, up to MaxFailedBackoff.
	FailedBackoff    = 5 * time.Minute
	MaxFailedBackoff = time.Hour
	// UnreadableGrace is how long a venue cannot be read before the user is told,
	// so that one missed read is not.
	UnreadableGrace = 2 * time.Minute
	// ClearFor is how long a leg has to stay at or over its trigger before an
	// episode ends, so that one that moves around it is not told about again.
	ClearFor = 5 * time.Minute
)

var (
	two            = decimal.NewFromInt(2)
	defaultTrigger = decimal.NewFromInt(20)
	defaultTarget  = decimal.NewFromInt(35)
	// maxTarget is the furthest a top-up aims: nothing is gained beyond it, and a
	// leg's distance stays under 100.
	maxTarget = decimal.NewFromInt(90)
	// minAmount is the least that is sent: less is not worth a transfer.
	minAmount = decimal.RequireFromString("0.01")
)

// Defaults are the trigger and target of a position that names none: 20% and
// 35% at up to 2x, smaller in proportion above, since such a leg starts about
// 1/leverage from liquidation.
func Defaults(leverage int) (trigger, target decimal.Decimal) {
	if leverage <= 2 {
		return defaultTrigger, defaultTarget
	}
	lever := decimal.NewFromInt(int64(leverage))
	return defaultTrigger.Mul(two).DivRound(lever, 2), defaultTarget.Mul(two).DivRound(lever, 2)
}

// Validate refuses distances that could never work.
func Validate(trigger, target decimal.Decimal) error {
	switch {
	case !trigger.IsPositive():
		return errors.New("trigger_pct must be over 0")
	case !target.GreaterThan(trigger):
		return errors.New("target_pct must be over trigger_pct")
	case target.GreaterThan(maxTarget):
		return errors.New("target_pct must not be over " + maxTarget.String())
	}
	return nil
}

// Room is what a top-up is held to: the most of one transfer, what is left
// today of the leg's and the account's caps, and what the account is to be left
// with free.
type Room struct {
	Transfer, Leg, Account, Reserve decimal.Decimal
}

// Capped says why nothing can be added because a cap is spent, or "" while there
// is room. It is asked before the venue is read.
func (r Room) Capped() domain.TopUpBlock {
	switch {
	case r.Leg.LessThan(minAmount):
		return domain.TopUpLegCap
	case r.Account.LessThan(minAmount):
		return domain.TopUpAccountCap
	}
	return ""
}

// Amount is what to add when need is what would put the leg at its target and
// the account holds free. It is need, held to every limit and cut to 4
// decimals. With less than the least worth sending it is zero, and block names
// the limit that left nothing.
func Amount(need decimal.Decimal, room Room, free decimal.Decimal) (amount decimal.Decimal, block domain.TopUpBlock) {
	spare := free.Sub(room.Reserve)
	amount = decimal.Max(need, minAmount)
	for _, limit := range []decimal.Decimal{room.Transfer, room.Leg, room.Account, spare} {
		amount = decimal.Min(amount, limit)
	}
	amount = amount.RoundFloor(4)
	if amount.GreaterThanOrEqual(minAmount) {
		return amount, ""
	}
	switch {
	case spare.LessThan(minAmount):
		return decimal.Zero, domain.TopUpNoBalance
	case room.Leg.LessThan(minAmount):
		return decimal.Zero, domain.TopUpLegCap
	case room.Account.LessThan(minAmount):
		return decimal.Zero, domain.TopUpAccountCap
	}
	// A cap of one transfer under the least worth sending.
	return decimal.Zero, domain.TopUpRefused
}

// Wait says how much longer a leg is left alone after its transfers: ended is
// when the last one finished, whoever asked for it, and failures is how many
// automatic top-ups in a row have failed since the last one that did not. Zero
// is no wait.
func Wait(ended *time.Time, failures int, now time.Time) time.Duration {
	if ended == nil {
		return 0
	}
	wait := Cooldown
	if failures > 0 {
		wait = MaxFailedBackoff
		if failures <= 4 {
			wait = min(FailedBackoff<<(failures-1), MaxFailedBackoff)
		}
	}
	return max(ended.Add(wait).Sub(now), 0)
}

// Observation is what is seen of a leg that opted in.
type Observation struct {
	// Needs is that the leg is under its trigger.
	Needs bool
	// Block is why it is given nothing, "" when nothing stands in the way.
	Block domain.TopUpBlock
}

// Step is what is remembered of a leg after it was seen as o at now, and whether
// the user is to be told of o.Block. s is not changed. A leg whose distance is
// not known is not observed at all.
func Step(s domain.MarginTopUpState, o Observation, now time.Time) (domain.MarginTopUpState, bool) {
	s.Told = slices.Clone(s.Told)
	if !o.Needs {
		s.Reason, s.Since = "", nil
		if len(s.Told) == 0 {
			s.ClearSince = nil
			return s, false
		}
		if s.ClearSince == nil {
			s.ClearSince = &now
		} else if now.Sub(*s.ClearSince) >= ClearFor {
			s.Told, s.ClearSince = nil, nil
		}
		return s, false
	}
	s.ClearSince = nil
	if o.Block == "" {
		s.Reason, s.Since = "", nil
		return s, false
	}
	if s.Reason != o.Block || s.Since == nil {
		s.Reason, s.Since = o.Block, &now
	}
	if slices.Contains(s.Told, o.Block) || (o.Block == domain.TopUpUnreadable && now.Sub(*s.Since) < UnreadableGrace) {
		return s, false
	}
	s.Told = append(s.Told, o.Block)
	return s, true
}

// Changed reports whether b differs from a, and so has to be stored.
func Changed(a, b domain.MarginTopUpState) bool {
	same := func(x, y *time.Time) bool {
		return (x == nil && y == nil) || (x != nil && y != nil && x.Equal(*y))
	}
	return a.Reason != b.Reason || !slices.Equal(a.Told, b.Told) ||
		!same(a.Since, b.Since) || !same(a.ClearSince, b.ClearSince)
}
