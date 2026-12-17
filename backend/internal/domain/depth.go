package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// What the order books of a pair's two markets say a size would fill at
// (issue #176). internal/pkg/depth does the arithmetic, on books read once for
// the request that asks and never cached. Quantities are in base units and
// every percentage is in percent.

// DefaultWarnImpactPct is depth.warn_impact_pct when none is set, in percent.
// On the top funding pairs it flagged the one thin book and no other (measured
// on #162).
var DefaultWarnImpactPct = decimal.New(5, -1)

// PairDepth is one size walked in and out of both legs of a pair.
type PairDepth struct {
	Quantity decimal.Decimal `json:"quantity"` // base units walked on each leg
	Long     LegDepth        `json:"long"`
	Short    LegDepth        `json:"short"`

	// The spreads at the average fills, a positive value being a gain: going in
	// the short's sale less the long's purchase, coming out the long's sale less
	// the short's purchase. Null when a leg it needs cannot be filled.
	EntrySpreadPct decimal.NullDecimal `json:"entry_spread_pct"`
	ExitSpreadPct  decimal.NullDecimal `json:"exit_spread_pct"`
}

// LegDepth is what one leg's book says.
type LegDepth struct {
	ExchangeID string `json:"exchange_id"`

	// Mid is the middle of the book's best bid and best ask, which the impacts
	// are measured from. The funding simulation charges the gap between the two
	// legs' mids when it is against the trade (issue #202). It is positive when
	// the book was walked.
	Mid decimal.Decimal `json:"mid"`

	In  DepthFill `json:"in"`  // the long leg buys, the short leg sells
	Out DepthFill `json:"out"` // the long leg sells, the short leg buys

	BookTime time.Time `json:"book_time"` // the venue's time on the book
	AgeMs    int64     `json:"age_ms"`    // since book_time, when it was read
}

// DepthFill is what a market order of the size would take from one side of a
// book. When the levels read hold less than the size there is no price, only
// that the impact is more than impact_over_pct.
type DepthFill struct {
	AvgPrice   decimal.NullDecimal `json:"avg_price"`
	WorstPrice decimal.NullDecimal `json:"worst_price"`
	// ImpactPct is how far the average fill is from the middle of the book, and
	// BeyondBestPct how much of that lies beyond the best price: the impact
	// less half the bid-ask width.
	ImpactPct     decimal.NullDecimal `json:"impact_pct"`
	BeyondBestPct decimal.NullDecimal `json:"beyond_best_pct"`
	Exhausted     bool                `json:"exhausted"`
	ImpactOverPct decimal.NullDecimal `json:"impact_over_pct"`
}

// Why a depth, or the costs that need one, could not be worked out.
const (
	DepthNoReader       = "no_reader"       // the API reads no order book of the venue
	DepthNoMarket       = "no_market"       // the market is unknown, or states no size in base units
	DepthReadFailed     = "read_failed"     // the venue's book could not be read
	DepthUnusableBook   = "unusable_book"   // the book is old, has no time, or is not a book
	DepthNoPrice        = "no_price"        // no price to turn a size in money into a quantity
	DepthNotEnoughDepth = "depth_exhausted" // the levels read hold less than the size
	DepthOverLimit      = "depth_limit"     // the impact going in is above the open's max impact
)

// The warnings an open preflight gives for thin books. They never change
// can_open.
const (
	// WarningThinDepth is a leg whose impact, going in or coming out, is above
	// depth.warn_impact_pct.
	WarningThinDepth = "thin_depth"
	// WarningDepthExhausted is a leg the levels read cannot fill.
	WarningDepthExhausted = DepthNotEnoughDepth
)

// DepthIssue is one reason a depth, or the costs that need it, is missing.
type DepthIssue struct {
	ExchangeID string       `json:"exchange_id"`
	Side       PositionSide `json:"side"` // the leg
	Reason     string       `json:"reason"`
	Message    string       `json:"message"`
}
