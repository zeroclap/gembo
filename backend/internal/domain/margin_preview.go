package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// MarginPreview is what adding margin to a leg is expected to do (issue #352).
// It is an estimate from the venue's figures as last read: nothing is reserved,
// stored or sent. A figure that is not known is null, never 0.
type MarginPreview struct {
	Leg        string          `json:"leg"`
	ExchangeID string          `json:"exchange_id"`
	Coin       string          `json:"coin"`
	Amount     decimal.Decimal `json:"amount"`
	// FreeBalance is what the leg's account held free of Coin when it was last
	// read, at BalanceAt.
	FreeBalance     decimal.NullDecimal `json:"free_balance"`
	BalanceAt       *time.Time          `json:"balance_at,omitempty"`
	OverFreeBalance bool                `json:"over_free_balance"`

	LiquidationPrice         decimal.NullDecimal `json:"liquidation_price"`
	DistancePct              decimal.NullDecimal `json:"distance_pct"`
	ExpectedLiquidationPrice decimal.NullDecimal `json:"expected_liquidation_price"`
	ExpectedDistancePct      decimal.NullDecimal `json:"expected_distance_pct"`
	// Unknown is why the result cannot be estimated, in words.
	Unknown string `json:"unknown,omitempty"`
}
