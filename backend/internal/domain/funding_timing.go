package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// FundingTiming is when a pair's funding falls due from now on, and what that
// says of when to enter it or leave it (issue #366). internal/pkg/fundingtiming
// works it out and has the rules. Every percentage is in percent of the size,
// positive when received, and all of it rests on today's rates holding: a rate
// moves until it is paid.
//
// An opportunity carries Entry and an open position Exit. It informs: ranking,
// Recommended, can_open and every order are as they are without it.
type FundingTiming struct {
	// Unknown says why there is no advice: nothing below is then more than the
	// payments that are known. Empty when it could be worked out.
	Unknown FundingTimingUnknown `json:"unknown,omitempty"`

	// The next payment of each leg, each at its own time, and the next of the
	// pair, which is both together only when they fall due together. Null when the
	// time or interval of a leg it needs is not known.
	LongNext  *FundingDue `json:"long_next"`
	ShortNext *FundingDue `json:"short_next"`
	Next      *FundingDue `json:"next"`

	CycleHours int `json:"cycle_hours"` // after which the payments repeat; 0 when unknown

	Entry *FundingEntry `json:"entry,omitempty"`
	// Exit is absent, with nothing Unknown, when no payment of the coming cycle is
	// a net charge.
	Exit *FundingExit `json:"exit,omitempty"`
}

// FundingTimingUnknown says why the payments ahead of a pair cannot be told.
type FundingTimingUnknown string

const (
	// FundingTimingNoRate: a leg has no funding rate that is fresh enough.
	FundingTimingNoRate FundingTimingUnknown = "no_funding_rate"
	// FundingTimingNoInterval: a venue does not state how often a leg is paid.
	FundingTimingNoInterval FundingTimingUnknown = "unknown_interval"
	// FundingTimingNoTime: a venue does not state when a leg is next paid, or the
	// time it stated is long past.
	FundingTimingNoTime FundingTimingUnknown = "unknown_payment_time"
)

// FundingDue is a funding payment that is ahead.
type FundingDue struct {
	At         time.Time       `json:"at"`
	PaymentPct decimal.Decimal `json:"payment_pct"` // in percent, unlike NextPaymentInfo's
	// PaymentUSD is the amount on what a position holds; null for an opportunity
	// and when a leg's notional is not known.
	PaymentUSD decimal.NullDecimal `json:"payment_usd"`
}

// FundingEntryAdvice is when to enter a funding pair, for its payments alone.
type FundingEntryAdvice string

const (
	// FundingEnterNow: no payment ahead leaves the position below where it began.
	FundingEnterNow FundingEntryAdvice = "now"
	// FundingEnterWait: entering after a payment that is ahead avoids a charge.
	FundingEnterWait FundingEntryAdvice = "wait"
	// FundingEntryPays: over a whole cycle this direction pays, whenever it is
	// entered.
	FundingEntryPays FundingEntryAdvice = "pays"
)

// FundingEntry says whether waiting is worth more than entering now, for the
// same time of leaving.
type FundingEntry struct {
	Advice FundingEntryAdvice `json:"advice"`
	// The rest is set for FundingEnterWait alone. AfterPaymentAt is the payment to
	// let pass, WaitUntil that and a margin, and EnterBefore the payment after it,
	// which an entry before then still collects.
	AfterPaymentAt *time.Time          `json:"after_payment_at"`
	WaitUntil      *time.Time          `json:"wait_until"`
	EnterBefore    *time.Time          `json:"enter_before"`
	SavesPct       decimal.NullDecimal `json:"saves_pct"`
}

// FundingExit is the next net charge of an open position and what the three
// choices before it come to. ClosePct, HoldPct and ReopenPct each count the
// payments from now until CompareUntil, one cycle from the charge: what was
// received before now is in none of them, and neither is the cost of the first
// open and the last close, which every choice pays.
type FundingExit struct {
	Charge      FundingDue `json:"charge"`       // its payment is negative
	CloseBefore time.Time  `json:"close_before"` // the charge less a margin
	// LowestPct is the most that the charge and those after it take before they
	// are made up for, reached at LowestAt: the charge itself when only one is due.
	LowestAt  time.Time       `json:"lowest_at"`
	LowestPct decimal.Decimal `json:"lowest_pct"`
	// MadeUpAt is when the payments since the charge have made up for it; null
	// when they do not within a cycle.
	MadeUpAt *time.Time `json:"made_up_at"`

	CompareUntil time.Time       `json:"compare_until"`
	ClosePct     decimal.Decimal `json:"close_pct"` // closed for good before the charge
	HoldPct      decimal.Decimal `json:"hold_pct"`  // held through it

	// Closed before the charge and opened again at ReopenFrom, less a second round
	// trip: the taker fees of closing and opening and both books' widths as they
	// are now. Null when a part of the cost is not known.
	ReopenFrom       time.Time           `json:"reopen_from"`
	RoundTripFeesPct decimal.NullDecimal `json:"round_trip_fees_pct"`
	BookCostPct      decimal.NullDecimal `json:"book_cost_pct"` // a cost, so not negative
	ReopenCostPct    decimal.NullDecimal `json:"reopen_cost_pct"`
	ReopenPct        decimal.NullDecimal `json:"reopen_pct"`
}

// FundingRecent is what a pair really paid at its latest payments, to set beside
// what is predicted.
type FundingRecent struct {
	Payments []PaidPayment    `json:"payments"` // the latest first; none when Missing says why
	Missing  []FundingMissing `json:"missing"`
}

// PaidPayment is one time at which a leg or both were paid, in percent of the
// size, positive when received. A leg that was not due then is null.
type PaidPayment struct {
	At       time.Time           `json:"at"`
	LongPct  decimal.NullDecimal `json:"long_pct"`
	ShortPct decimal.NullDecimal `json:"short_pct"`
	NetPct   decimal.Decimal     `json:"net_pct"`
}
