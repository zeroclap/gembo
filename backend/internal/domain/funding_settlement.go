package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// FundingSettlement is a funding payment a venue has made on a perpetual
// contract: the rate that was paid, not the one predicted for it (FundingRate).
type FundingSettlement struct {
	ExchangeID string          `json:"exchange_id"`
	Symbol     string          `json:"symbol"`
	SettledAt  time.Time       `json:"settled_at"` // UTC, truncated to the second
	Rate       decimal.Decimal `json:"rate"`       // a fraction of the notional, as FundingRate.Rate; positive: longs paid shorts
}
