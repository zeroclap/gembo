package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// Fill is one execution of an order, as the venue's own trade list reports it
// (issue #69). Net P&L is computed from fills, not from what an order reply
// said: a Binance futures order states no fee at all.
type Fill struct {
	ID         string `json:"id"`
	UserID     string `json:"user_id"`
	PositionID string `json:"position_id"`
	// OrderID is Gembo's order record. Empty for a fill of an order Gembo did not
	// send: the leg was closed or reduced at the venue.
	OrderID         string          `json:"order_id,omitempty"`
	ExchangeID      string          `json:"exchange_id"`
	ExchangeOrderID string          `json:"exchange_order_id,omitempty"`
	TradeID         string          `json:"trade_id"`
	Symbol          string          `json:"symbol"`
	Side            OrderSide       `json:"side"`
	Leg             string          `json:"leg"`    // "long" or "short"
	Action          string          `json:"action"` // "open" or "close"
	Price           decimal.Decimal `json:"price"`
	Qty             decimal.Decimal `json:"qty"` // contracts
	ContractSize    decimal.Decimal `json:"contract_size"`
	FeeCost         decimal.Decimal `json:"fee_cost"` // positive = paid, negative = rebate
	FeeCurrency     string          `json:"fee_currency"`
	Liquidity       string          `json:"liquidity"` // "maker", "taker" or "" when not stated
	// FeePrice is what one unit of FeeCurrency was worth in the settle currency
	// when the fill was recorded, where the two differ. Zero means not known: the
	// fee is then left out of net P&L, and the report says so.
	FeePrice       decimal.Decimal `json:"fee_price"`
	FeePriceSource string          `json:"fee_price_source,omitempty"`
	FilledAt       time.Time       `json:"filled_at"`
	Raw            json.RawMessage `json:"raw,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

// PnLKind says what one dated amount of a position's P&L is.
type PnLKind string

const (
	PnLKindPrice   PnLKind = "price"
	PnLKindFunding PnLKind = "funding"
	PnLKindFee     PnLKind = "fee"
)

// PnLEntry is one dated amount of a position's P&L, in the settle currency and
// signed as it moves net P&L: a fee paid is negative.
type PnLEntry struct {
	At         time.Time       `json:"at"`
	ExchangeID string          `json:"exchange_id"`
	Leg        string          `json:"leg"`
	Kind       PnLKind         `json:"kind"`
	Amount     decimal.Decimal `json:"amount"`
}

// LegPnL is what one leg of a position has realized.
type LegPnL struct {
	Leg           string          `json:"leg"`
	ExchangeID    string          `json:"exchange_id"`
	OpenedBaseQty decimal.Decimal `json:"opened_base_qty"`
	ClosedBaseQty decimal.Decimal `json:"closed_base_qty"`
	EntryPrice    decimal.Decimal `json:"entry_price"` // average of the opening fills
	ExitPrice     decimal.Decimal `json:"exit_price"`  // average of the closing fills
	PricePnL      decimal.Decimal `json:"price_pnl"`
	Funding       decimal.Decimal `json:"funding"` // positive = received
	Fees          decimal.Decimal `json:"fees"`    // positive = paid
	Net           decimal.Decimal `json:"net"`     // price_pnl + funding - fees
	// UnconvertedFees are fees in a currency with no recorded price. They are
	// not in Fees or Net.
	UnconvertedFees map[string]decimal.Decimal `json:"unconverted_fees,omitempty"`
}

// LegSlippage is how one leg's opening fills compare with the quote the
// opportunity showed. Positive means worse than the quote.
type LegSlippage struct {
	ExpectedPrice decimal.Decimal `json:"expected_price"` // ask for the long leg, bid for the short one
	FilledPrice   decimal.Decimal `json:"filled_price"`
	SlippagePct   decimal.Decimal `json:"slippage_pct"`
	SlippageCost  decimal.Decimal `json:"slippage_cost"` // settle currency
}

// ExpectedPnL is what the opportunity snapshot taken at open promised, beside
// what was filled.
type ExpectedPnL struct {
	EntrySpreadPct       decimal.Decimal `json:"entry_spread_pct"`
	FilledEntrySpreadPct decimal.Decimal `json:"filled_entry_spread_pct"`
	Long                 LegSlippage     `json:"long"`
	Short                LegSlippage     `json:"short"`
	// Funding is what the snapshot's rates would have paid at the settlements
	// the position was held over. Nil when the snapshot holds no funding rates.
	Funding            *decimal.Decimal `json:"funding,omitempty"`
	FundingSettlements int              `json:"funding_settlements"` // expected, both legs
	FundingRecorded    int              `json:"funding_recorded"`    // payments stored
	// Fees are the snapshot's taker rates applied to what was filled.
	Fees decimal.Decimal `json:"fees"`
}

// LegPrediction sets what the books predicted for a leg's open orders beside
// what they filled (issue #177). It covers the orders that have both a
// prediction and fills, weighted by what each filled.
type LegPrediction struct {
	BaseQty        decimal.Decimal `json:"base_qty"`        // what those orders filled
	QuotedPrice    decimal.Decimal `json:"quoted_price"`    // the best price right before each
	PredictedPrice decimal.Decimal `json:"predicted_price"` // the average fill its size had then
	FilledPrice    decimal.Decimal `json:"filled_price"`    // the average of its fills
}

// FillPrediction is the predicted and filled prices of a position opened with a
// max impact. A leg is null when none of its orders has both.
type FillPrediction struct {
	Long  *LegPrediction `json:"long,omitempty"`
	Short *LegPrediction `json:"short,omitempty"`
}

// PositionPnL is a position's realized P&L, computed from its stored fills and
// funding payments. Unrealized P&L is not part of it.
type PositionPnL struct {
	PositionID string          `json:"position_id"`
	Symbol     string          `json:"symbol"`
	Strategy   ArbitrageType   `json:"strategy"`
	Status     PositionStatus  `json:"status"`
	Currency   string          `json:"currency"` // settle currency of every amount
	Long       LegPnL          `json:"long"`
	Short      LegPnL          `json:"short"`
	PricePnL   decimal.Decimal `json:"price_pnl"`
	Funding    decimal.Decimal `json:"funding"`
	Fees       decimal.Decimal `json:"fees"`
	Net        decimal.Decimal `json:"net"`
	// Complete is false when something the net should hold is missing; Issues
	// says what.
	Complete bool     `json:"complete"`
	Issues   []string `json:"issues,omitempty"`
	// Expected is nil when there is nothing to compare with; ExpectedNote says why.
	Expected     *ExpectedPnL `json:"expected,omitempty"`
	ExpectedNote string       `json:"expected_note,omitempty"`
	// Predicted is what the books said right before the open orders, beside what
	// they filled. Nil when no order was sent with a book read.
	Predicted  *FillPrediction `json:"predicted,omitempty"`
	Entries    []PnLEntry      `json:"entries"`
	ComputedAt time.Time       `json:"computed_at"`
}

// PnLTotal is the sum of the P&L entries that share a key and a currency.
type PnLTotal struct {
	Key      string          `json:"key,omitempty"`
	Currency string          `json:"currency"`
	PricePnL decimal.Decimal `json:"price_pnl"`
	Funding  decimal.Decimal `json:"funding"`
	Fees     decimal.Decimal `json:"fees"`
	Net      decimal.Decimal `json:"net"`
}

// PnLSummary adds up a user's positions by UTC day, venue and strategy.
type PnLSummary struct {
	From       string     `json:"from,omitempty"` // first UTC day, inclusive
	To         string     `json:"to,omitempty"`   // last UTC day, inclusive
	Total      []PnLTotal `json:"total"`          // one per currency
	ByDay      []PnLTotal `json:"by_day"`
	ByVenue    []PnLTotal `json:"by_venue"`
	ByStrategy []PnLTotal `json:"by_strategy"`
	// Incomplete lists positions counted above whose P&L misses something.
	Incomplete []string `json:"incomplete,omitempty"`
	// NotComputed lists closed positions that have no stored P&L, so are not
	// counted at all.
	NotComputed []string `json:"not_computed,omitempty"`
}

// PositionRef names a position of a user.
type PositionRef struct {
	UserID     string
	PositionID string
}
