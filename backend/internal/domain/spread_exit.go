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
	// A usable quote has a positive bid and ask, so the midpoint is positive.
	return ExitSpreadOf(long.Bid, short.Ask).Decimal, nil
}

var (
	exitTwo     = decimal.NewFromInt(2)
	exitHundred = decimal.NewFromInt(100)
)

// ExitSpreadOf is the formula of ExitSpreadPct, for quotes the caller has already
// found usable: (short ask - long bid) over their midpoint, in percent, positive
// when closing costs. It is the one place the formula is written, so that what an
// opportunity serves and what the spread monitor acts on cannot disagree (issue
// #236). It is null when the midpoint is not positive, which a usable quote never
// gives.
func ExitSpreadOf(longBid, shortAsk decimal.Decimal) decimal.NullDecimal {
	mid := shortAsk.Add(longBid).Div(exitTwo)
	if !mid.IsPositive() {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(shortAsk.Sub(longBid).Div(mid).Mul(exitHundred))
}

// BookRoundTrip is what opening and closing at once loses to the two books'
// widths, before fees: the entry spread less the exit spread, in percent, both at
// the same two quotes (issue #236). It keeps the entry spread's sign, so it is
// never positive, and it is the sum of the two legs' bid-ask widths over the
// midpoint, not the gap between the venues, which cancels out. (It is that sum
// only approximately: each spread is over its own midpoint.) It is null when the
// exit spread is, so an offer from before the exit spread was served reads as
// unknown and not as free.
//
// "Round trip" alone, in the fees and in gembo, is the round-trip fees.
func BookRoundTrip(entryPct decimal.Decimal, exitPct decimal.NullDecimal) decimal.NullDecimal {
	if !exitPct.Valid {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(entryPct.Sub(exitPct.Decimal))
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
