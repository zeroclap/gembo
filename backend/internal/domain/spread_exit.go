package domain

import (
	"errors"
	"time"

	"github.com/shopspring/decimal"
)

// ErrNoTicker means a leg has no quote at all: none was written, or it expired.
var ErrNoTicker = errors.New("no ticker")

// LegQuoteError says which leg of a spread position has no usable quote, and why.
type LegQuoteError struct {
	Leg string // "long" or "short"
	Err error
}

func (e *LegQuoteError) Error() string { return e.Leg + " leg: " + e.Err.Error() }

// Unwrap returns the reason the leg's quote is not usable.
func (e *LegQuoteError) Unwrap() error { return e.Err }

// ExitSpreadPct is the spread, in percent, that a spread position can be closed
// at, given the quotes of its two legs. Closing sells the long leg at its bid and
// buys back the short leg at its ask, so it is (short ask - long bid) over their
// midpoint. That is wider than the spread an opportunity shows, which is at the
// prices for opening, by both bid-ask widths (issue #61).
//
// Both quotes must be usable under policy (issue #60). Otherwise the error is a
// *LegQuoteError and there is no spread to act on. A nil ticker is a missing one.
func ExitSpreadPct(long, short *Ticker, now time.Time, policy QualityPolicy) (decimal.Decimal, error) {
	if err := checkLegQuote("long", long, now, policy); err != nil {
		return decimal.Zero, err
	}
	if err := checkLegQuote("short", short, now, policy); err != nil {
		return decimal.Zero, err
	}
	mid := short.Ask.Add(long.Bid).Div(decimal.NewFromInt(2))
	return short.Ask.Sub(long.Bid).Div(mid).Mul(decimal.NewFromInt(100)), nil
}

func checkLegQuote(leg string, t *Ticker, now time.Time, policy QualityPolicy) error {
	if t == nil {
		return &LegQuoteError{Leg: leg, Err: ErrNoTicker}
	}
	if err := t.CheckUsable(now, policy); err != nil {
		return &LegQuoteError{Leg: leg, Err: err}
	}
	return nil
}

// HasSpreadThresholds reports whether a target or a stop-loss is set.
func (p *Position) HasSpreadThresholds() bool {
	return !p.TargetSpreadPct.IsZero() || !p.StopLossSpreadPct.IsZero()
}

// SpreadCloseReason returns the threshold that exitSpreadPct (see ExitSpreadPct)
// meets, if either: the target once the spread has narrowed to it, or the
// stop-loss once it has widened to it. A zero threshold is not set.
func (p *Position) SpreadCloseReason(exitSpreadPct decimal.Decimal) (CloseReason, bool) {
	if !p.TargetSpreadPct.IsZero() && exitSpreadPct.LessThanOrEqual(p.TargetSpreadPct) {
		return CloseReasonTargetReached, true
	}
	if !p.StopLossSpreadPct.IsZero() && exitSpreadPct.GreaterThanOrEqual(p.StopLossSpreadPct) {
		return CloseReasonStopLoss, true
	}
	return "", false
}
