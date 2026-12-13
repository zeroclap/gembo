package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// FundingPaid is what a funding pair has actually paid, in its current
// direction: the short leg's settlements less the long leg's (issue #170). The
// rules are in internal/pkg/fundinghistory. A value over a window that is not
// complete is null.
type FundingPaid struct {
	PaidPct24h decimal.NullDecimal `json:"paid_pct_24h"` // percent of the notional, as the next two
	PaidPct3d  decimal.NullDecimal `json:"paid_pct_3d"`
	PaidPct7d  decimal.NullDecimal `json:"paid_pct_7d"`
	PaidAPR24h decimal.NullDecimal `json:"paid_apr_24h"` // the same over a year, comparable with apr
	PaidAPR3d  decimal.NullDecimal `json:"paid_apr_3d"`
	PaidAPR7d  decimal.NullDecimal `json:"paid_apr_7d"`

	Window24h FundingWindow `json:"window_24h"`
	Window3d  FundingWindow `json:"window_3d"`
	Window7d  FundingWindow `json:"window_7d"`

	// AgainstBuckets7d is how many of the Buckets7d whole 8-hour UTC buckets of
	// the last 7 days the pair paid the wrong way in.
	AgainstBuckets7d *int `json:"against_buckets_7d"`
	Buckets7d        *int `json:"buckets_7d"`

	// CurrentVsPaid7d is apr / paid_apr_7d; null when that is not known or zero.
	CurrentVsPaid7d decimal.NullDecimal `json:"current_vs_paid_7d"`
	// IntervalChanged7d says that the time between either leg's settlements was
	// not the same all through the last 7 days.
	IntervalChanged7d *bool `json:"interval_changed_7d"`

	AsOf FundingAsOf `json:"as_of"`
}

// FundingWindow says whether the stored history of both legs covers a window.
type FundingWindow struct {
	Complete bool             `json:"complete"`
	Missing  []FundingMissing `json:"missing"` // empty when complete
}

// FundingMissing is a leg whose history does not cover a window, and why.
type FundingMissing struct {
	ExchangeID string               `json:"exchange_id"`
	Side       PositionSide         `json:"side"`
	Reason     FundingMissingReason `json:"reason"`
}

// FundingMissingReason says why a leg's history does not cover a window.
type FundingMissingReason string

const (
	// FundingNoHistory: the venue has no settlement for the contract.
	FundingNoHistory FundingMissingReason = "no_history"
	// FundingListedAfterWindowStart: the contract is younger than the window.
	FundingListedAfterWindowStart FundingMissingReason = "listed_after_window_start"
	// FundingGap: two settlements are further apart than any interval.
	FundingGap FundingMissingReason = "gap"
	// FundingNotYetBackfilled: the collector has not read it, or not this far.
	FundingNotYetBackfilled FundingMissingReason = "not_yet_backfilled"
)

// FundingAsOf is the last settlement of each leg that the values include; null
// when none is stored.
type FundingAsOf struct {
	Long  *time.Time `json:"long"`
	Short *time.Time `json:"short"`
}

// ContractFundingHistory is what is stored of one contract's funding history.
type ContractFundingHistory struct {
	Coverage    FundingCoverage
	Settlements []FundingSettlement // oldest first
}
