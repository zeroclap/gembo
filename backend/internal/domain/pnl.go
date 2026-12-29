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

// PnLEntry is one dated amount of a position's P&L, in its leg's currency and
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
	Leg        string `json:"leg"`
	ExchangeID string `json:"exchange_id"`
	// Currency is the coin the leg settles in, which its amounts are in. Empty in
	// a report stored before it was kept, where it is the report's.
	Currency      string          `json:"currency,omitempty"`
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
	// BaseQty is what those opening fills hold, in base units. With the expected
	// price it is the weight of this slippage in a summary (issue #208). Zero in a
	// report stored before it was kept, which a summary then leaves out and names
	// until it is computed again.
	BaseQty      decimal.Decimal `json:"base_qty"`
	SlippagePct  decimal.Decimal `json:"slippage_pct"`
	SlippageCost decimal.Decimal `json:"slippage_cost"` // settle currency
}

// ExpectedPnL is what the offer the position was opened on promised, beside what
// was filled.
type ExpectedPnL struct {
	EntrySpreadPct       decimal.Decimal `json:"entry_spread_pct"`
	FilledEntrySpreadPct decimal.Decimal `json:"filled_entry_spread_pct"`
	Long                 LegSlippage     `json:"long"`
	Short                LegSlippage     `json:"short"`
	// Funding is what the offered rates would have paid at the settlements the
	// position was held over. Nil when the offer holds no funding rates.
	Funding            *decimal.Decimal `json:"funding,omitempty"`
	FundingSettlements int              `json:"funding_settlements"` // expected, both legs
	FundingRecorded    int              `json:"funding_recorded"`    // payments stored
	// Fees are the offered taker rates applied to what was filled.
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
	PositionID string         `json:"position_id"`
	Symbol     string         `json:"symbol"`
	Strategy   ArbitrageType  `json:"strategy"`
	Status     PositionStatus `json:"status"`
	// Currency is what the totals are in: the coin both legs settle in, or both,
	// as "USDC+USDT", where they differ, and then a total counts 1 of one as 1 of
	// the other (issue #339).
	Currency string          `json:"currency"`
	Long     LegPnL          `json:"long"`
	Short    LegPnL          `json:"short"`
	PricePnL decimal.Decimal `json:"price_pnl"`
	Funding  decimal.Decimal `json:"funding"`
	Fees     decimal.Decimal `json:"fees"`
	Net      decimal.Decimal `json:"net"`
	// Complete is false when something the net should hold is missing; Issues
	// says what.
	Complete bool     `json:"complete"`
	Issues   []string `json:"issues,omitempty"`
	// Expected is nil when there is nothing to compare with, and ExpectedNote says
	// why. Beside an Expected, a note says that what it compares with is untyped:
	// an offer from before offers were typed (issue #209).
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

// VenueSlippage is how the opening fills of the legs on one venue compare with
// the quotes of the offers that opened them (issue #208), in basis points: the
// cost of the fills against the quotes over what the quotes were worth, which is
// the mean of each leg's slippage weighted by its quoted notional (base quantity
// times the quoted price). Positive means worse than the quote. A position's two
// legs are on two venues.
type VenueSlippage struct {
	Venue      string          `json:"venue"`
	Legs       int             `json:"legs"` // legs counted
	SlippageBp decimal.Decimal `json:"slippage_bp"`
}

// EntrySpread sets the spread an offer showed at entry beside the spread its
// fills gave (issue #208): each is the mean, in percent, over the positions of
// one strategy, each position counting once.
type EntrySpread struct {
	Strategy    ArbitrageType   `json:"strategy"`
	Positions   int             `json:"positions"` // positions counted
	ExpectedPct decimal.Decimal `json:"expected_pct"`
	FilledPct   decimal.Decimal `json:"filled_pct"`
}

// HoldTime is how long closed positions were held, from opening to closing
// (issue #208), in whole seconds.
type HoldTime struct {
	// CloseReason is what the positions have in common. It is empty in the figure
	// over all of them (HoldTime), and in the row of the positions that have no
	// close reason (HoldByCloseReason).
	CloseReason CloseReason `json:"close_reason,omitempty"`
	Positions   int         `json:"positions"` // positions counted
	MeanSecs    int64       `json:"mean_secs"`
	MedianSecs  int64       `json:"median_secs"`
	MinSecs     int64       `json:"min_secs"`
	MaxSecs     int64       `json:"max_secs"`
}

// PnLLeftOut names a position that one of a summary's statistics does not count,
// and why (issue #208). Nothing is estimated in its place.
type PnLLeftOut struct {
	PositionID string `json:"position_id"`
	Reason     string `json:"reason"`
}

// PnLSummary adds up a user's positions by UTC day, venue, strategy and close
// reason.
type PnLSummary struct {
	From       string     `json:"from,omitempty"` // first UTC day, inclusive
	To         string     `json:"to,omitempty"`   // last UTC day, inclusive
	Total      []PnLTotal `json:"total"`          // one per currency
	ByDay      []PnLTotal `json:"by_day"`
	ByVenue    []PnLTotal `json:"by_venue"`
	ByStrategy []PnLTotal `json:"by_strategy"`
	// ByCloseReason is keyed by the position's close reason; the key is empty for
	// a position that has none, one that is still held.
	ByCloseReason []PnLTotal `json:"by_close_reason"`
	// Incomplete lists positions counted above whose P&L misses something.
	Incomplete []string `json:"incomplete,omitempty"`
	// NotComputed lists closed positions that have no stored P&L, so are not
	// counted at all.
	NotComputed []string `json:"not_computed,omitempty"`

	// The statistics below count a position only when its P&L is complete and what
	// they compare is stored; the others are named in EntryLeftOut and HoldLeftOut.
	// A position is placed in a day by its opening for the entry figures and by
	// its closing for the hold time.
	EntrySlippage []VenueSlippage `json:"entry_slippage"`
	EntrySpread   []EntrySpread   `json:"entry_spread"`
	EntryLeftOut  []PnLLeftOut    `json:"entry_left_out,omitempty"`
	// HoldTime covers every position counted; null when there is none.
	HoldTime          *HoldTime    `json:"hold_time,omitempty"`
	HoldByCloseReason []HoldTime   `json:"hold_by_close_reason"`
	HoldLeftOut       []PnLLeftOut `json:"hold_left_out,omitempty"`
}

// PositionRef names a position of a user.
type PositionRef struct {
	UserID     string
	PositionID string
}
