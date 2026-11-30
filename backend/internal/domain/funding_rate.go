package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// FundingRate is the periodic funding payment for a perpetual contract.
type FundingRate struct {
	ExchangeID      string          `json:"exchange_id"`
	Symbol          string          `json:"symbol"`
	Rate            decimal.Decimal `json:"rate"` // e.g. -0.04 means -4%
	NextFundingTime time.Time       `json:"next_funding_time"`
	IntervalHours   int             `json:"interval_hours"` // typically 1, 4 or 8; 0 means the exchange did not report it (unknown)

	// Additional CCXT fields for richer analysis.
	MarkPrice           decimal.Decimal `json:"mark_price"`
	IndexPrice          decimal.Decimal `json:"index_price"`
	NextFundingRate     decimal.Decimal `json:"next_funding_rate"`     // predicted next rate (exchange-provided)
	PreviousFundingRate decimal.Decimal `json:"previous_funding_rate"` // previous period's rate
	InterestRate        decimal.Decimal `json:"interest_rate"`         // base interest rate component

	UpdatedAt  time.Time `json:"updated_at"`  // duplicate of FetchedAt, kept for API compatibility; remove once API consumers read fetched_at
	SourceTime time.Time `json:"source_time"` // exchange-reported timestamp; zero if absent
	FetchedAt  time.Time `json:"fetched_at"`  // local time the rate was polled
}

// HasKnownInterval reports whether the exchange reported the settlement
// interval. A rate with an unknown interval must not be normalised, compared
// across venues or annualised: no default interval is safe.
func (f FundingRate) HasKnownInterval() bool {
	return f.IntervalHours > 0
}
