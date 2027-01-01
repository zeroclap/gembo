package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Arbitrage represents a cross-exchange arbitrage opportunity for a single
// asset pair. The Type field identifies the strategy; exactly one of Funding
// or Spread is populated based on the type.
type Arbitrage struct {
	Type      ArbitrageType `json:"type"`
	Symbol    string        `json:"symbol"`
	ExchangeA string        `json:"exchange_a"` // alphabetically first exchange ID
	ExchangeB string        `json:"exchange_b"` // alphabetically second exchange ID

	// Only one of these is set, determined by Type.
	Funding *FundingArbitrage `json:"funding,omitempty"`
	Spread  *SpreadArbitrage  `json:"spread,omitempty"`

	// UpdatedAt is when arbitrage-worker last wrote the opportunity: the time of
	// the recompute that made what is stored (issue #250). The worker writes a row
	// only when its terms changed or its quote times fell behind (README of
	// arbitrage-worker), so a row whose recompute found nothing new keeps the time
	// of its last write, and a reader that wants how fresh its quotes are reads
	// their own times (QuoteTimes, Arbitrage.OldestQuoteAge), not this.
	UpdatedAt time.Time `json:"updated_at"`

	// OfferKey and Version identify the opportunity (issue #209): its Key and
	// its ContentVersion, which Identify sets before it is written.
	OfferKey string `json:"key,omitempty"`
	Version  string `json:"version,omitempty"`
}

// ArbitrageRemoval is what is published on a pair's channel
// (rediskey.ArbitragePairPubSub) when arbitrage-worker removes its opportunity:
// the pair stopped qualifying, because a quote or a funding rate went stale, a
// contract stopped trading or was delisted, or a venue no longer lists it
// (issue #250). The stored opportunity is gone when it is published.
//
// Removed is always true, and is what tells it from an Arbitrage, which is
// published on the same channels and has no such field.
type ArbitrageRemoval struct {
	Removed   bool          `json:"removed"`
	Type      ArbitrageType `json:"type"`
	Symbol    string        `json:"symbol"`
	ExchangeA string        `json:"exchange_a"`
	ExchangeB string        `json:"exchange_b"`
	// RemovedAt is when the worker removed it, by the clock that sets UpdatedAt,
	// so that a reader that holds the row can tell a removal from one that a later
	// write has already replaced.
	RemovedAt time.Time `json:"removed_at"`
}

// Direction returns the exchange the trade goes long on (for a spread, buys on)
// and the one it goes short on (sells on). Both are empty when a lacks the body
// of its type. ExchangeA and ExchangeB name the pair, not the direction.
func (a Arbitrage) Direction() (long, short string) {
	switch {
	case a.Type == ArbitrageTypeFunding && a.Funding != nil:
		return a.Funding.Long.ExchangeID, a.Funding.Short.ExchangeID
	case a.Type == ArbitrageTypeSpread && a.Spread != nil:
		return a.Spread.BuyExchangeID, a.Spread.SellExchangeID
	}
	return "", ""
}

// QuoteTimes says when the quote behind one side of an opportunity was made and
// when it reached Gembo. UpdatedAt alone does not: an opportunity computed now
// can be built on a quote that is several seconds old.
type QuoteTimes struct {
	SourceTime time.Time `json:"source_time"` // exchange-reported time of the bid/ask
	ReceivedAt time.Time `json:"received_at"` // local time that bid/ask was received
}

// QuoteTimesOf returns the times of the bid/ask held by t.
func QuoteTimesOf(t Ticker) QuoteTimes {
	return QuoteTimes{SourceTime: t.SourceTime, ReceivedAt: t.QuoteReceivedAt}
}

// FundingArbitrage holds funding-rate-specific data for an arbitrage opportunity.
// The strategy: open a long on one exchange and a short on another to capture
// the funding rate differential.
type FundingArbitrage struct {
	Long  ArbitrageLeg `json:"long"`  // exchange with lower normalized rate (you benefit as long)
	Short ArbitrageLeg `json:"short"` // exchange with higher normalized rate (you benefit as short)

	// Computed rates.
	NetRate8h decimal.Decimal `json:"net_rate_8h"` // short_rate_8h - long_rate_8h
	APR       decimal.Decimal `json:"apr"`         // annualized percentage

	// Spread.
	OpenSpread decimal.Decimal `json:"open_spread"` // (short_bid - long_ask) / midpoint * 100

	// What closing right now would cost (issue #236), at the same two quotes as
	// OpenSpread. ExitSpread is the measure of ExitSpreadPct, in percent,
	// (short_ask - long_bid) / midpoint * 100, where positive is a cost: the unit
	// a spread position's target and stop-loss are set in. BookRoundTripPct is
	// open_spread - exit_spread, so never positive: what opening and closing at
	// once loses to the two books' widths, before fees. Both are null for an
	// opportunity stored before they were served. Ranking and Recommended do
	// not look at them.
	ExitSpread       decimal.NullDecimal `json:"exit_spread"`
	BookRoundTripPct decimal.NullDecimal `json:"book_round_trip_pct"`

	// What can be traded on both legs at the quoted prices, in USD (issue
	// #174): the smaller of the two legs' values at the best price, going in
	// (long at its ask, short at its bid) and coming out (long at its bid, short
	// at its ask). Null when a size it needs is unknown. It is one level of the
	// book, so more may rest behind it. Ranking and Recommended do not look at
	// it.
	EntryTopUSD decimal.NullDecimal `json:"entry_top_usd"`
	ExitTopUSD  decimal.NullDecimal `json:"exit_top_usd"`

	// Fees based on real per-market taker/maker rates from the exchange.
	Fees ArbitrageFees `json:"fees"`

	// Timing.
	NextPayment NextPaymentInfo `json:"next_payment"`
	FullLoop    FullLoopInfo    `json:"full_loop"`

	// History is what the pair has actually paid (issue #170). Ranking and
	// Recommended do not look at it.
	History *FundingPaid `json:"history,omitempty"`

	// Timing is when each leg pays next and whether to enter now or wait (issue
	// #366). The API sets it when it serves the row, since it depends on the time;
	// it is never stored.
	Timing *FundingTiming `json:"timing,omitempty"`

	// Recommendation flag — set by the recommendation engine at query time.
	Recommended bool `json:"recommended"`
}

// ArbitrageLeg represents one side (long or short) of an arbitrage pair.
type ArbitrageLeg struct {
	ExchangeID      string          `json:"exchange_id"`
	FundingRate     decimal.Decimal `json:"funding_rate"`      // current rate
	IntervalHours   int             `json:"interval_hours"`    // 4, 8, etc.
	Rate8h          decimal.Decimal `json:"rate_8h"`           // normalized to 8h
	NextFundingAt   time.Time       `json:"next_funding_at"`   // next payment timestamp
	NextFundingRate decimal.Decimal `json:"next_funding_rate"` // predicted next rate
	Price           decimal.Decimal `json:"price"`
	Bid             decimal.Decimal `json:"bid"`
	Ask             decimal.Decimal `json:"ask"`
	MarkPrice       decimal.Decimal `json:"mark_price"`
	IndexPrice      decimal.Decimal `json:"index_price"`
	Volume24h       decimal.Decimal `json:"volume_24h"`
	MakerFeePct     decimal.Decimal `json:"maker_fee_pct"`
	TakerFeePct     decimal.Decimal `json:"taker_fee_pct"`
	ContractSize    decimal.Decimal `json:"contract_size"` // smallest tradeable unit in base currency

	Quote            QuoteTimes `json:"quote"`              // times of Bid and Ask
	FundingFetchedAt time.Time  `json:"funding_fetched_at"` // local time FundingRate was polled
}

// ArbitrageFees contains fee estimates for entering and exiting an arbitrage position.
type ArbitrageFees struct {
	OpenFeesPct      decimal.Decimal `json:"open_fees_pct"`       // taker on both legs to enter
	CloseFeesPct     decimal.Decimal `json:"close_fees_pct"`      // taker on both legs to exit
	RoundTripFeesPct decimal.Decimal `json:"round_trip_fees_pct"` // open + close
	NetAPRAfterFees  decimal.Decimal `json:"net_apr_after_fees"`  // APR minus round-trip fee drag
}

// NextPaymentInfo describes the very next funding payment across both legs.
type NextPaymentInfo struct {
	ExchangeID    string          `json:"exchange_id"`     // which exchange pays next
	Side          PositionSide    `json:"side"`            // Long or Short
	Rate          decimal.Decimal `json:"rate"`            // the rate for this payment
	PaymentPct    decimal.Decimal `json:"payment_pct"`     // your P&L for this single payment
	At            time.Time       `json:"at"`              // when it occurs
	TimeUntilSecs int64           `json:"time_until_secs"` // seconds from computation time
}

// FullLoopInfo describes the theoretical payment schedule for one complete
// funding cycle (LCM of both leg intervals).
type FullLoopInfo struct {
	DurationHours int             `json:"duration_hours"`   // LCM of both intervals
	Payments      []LoopPayment   `json:"payments"`         // ordered by AtHour
	NetPctPerLoop decimal.Decimal `json:"net_pct_per_loop"` // total P&L for one full cycle
}

// LoopPayment is a single funding payment within a full loop.
type LoopPayment struct {
	ExchangeID string          `json:"exchange_id"`
	Side       PositionSide    `json:"side"`        // Long or Short
	Rate       decimal.Decimal `json:"rate"`        // the funding rate applied
	PaymentPct decimal.Decimal `json:"payment_pct"` // your +/- for this step
	AtHour     int             `json:"at_hour"`     // hour offset within the loop
	Cumulative decimal.Decimal `json:"cumulative"`  // running P&L up to this point
}

// SimulationRequest contains parameters for simulating a position on an arbitrage
// opportunity. The caller provides the opportunity key and position sizing.
type SimulationRequest struct {
	Symbol          string          `json:"symbol"`
	LongExchangeID  string          `json:"long_exchange_id"`
	ShortExchangeID string          `json:"short_exchange_id"`
	PositionSize    decimal.Decimal `json:"position_size"` // notional value in USD (used when SizeType=price)
	Quantity        decimal.Decimal `json:"quantity"`      // base quantity (used when SizeType=quantity)
	SizeType        SizeType        `json:"size_type"`     // "price" or "quantity"
	SlippagePct     decimal.Decimal `json:"slippage_pct"`  // allowance beyond what the books say, in percent, each way
	HoldHours       decimal.Decimal `json:"hold_hours"`    // hold period in hours for hold-based simulation (e.g. 30)

	// EnterAt simulates entering then instead of now, zero for now (issue #366).
	// The position is closed when one entered now and held for HoldHours would be,
	// so that the two can be compared.
	EnterAt time.Time `json:"enter_at,omitzero"`
}

// SimulationResult contains the computed P&L simulation for an arbitrage opportunity.
type SimulationResult struct {
	PositionSize       decimal.Decimal `json:"position_size"`        // notional value in USD (may differ from input if size_type=quantity)
	ActualPositionSize decimal.Decimal `json:"actual_position_size"` // effective notional after floor-rounding (contracts * price * contract_size)
	Quantity           decimal.Decimal `json:"quantity"`             // base quantity (underlying asset amount)
	Contracts          decimal.Decimal `json:"contracts"`            // number of contracts
	Capital            decimal.Decimal `json:"capital"`              // actual capital required

	// The costs are null when the books could not say what the size would fill
	// at, and DepthIssues says why: no figure is given that leaves it out.
	EntryCost decimal.NullDecimal `json:"entry_cost"` // $ to open: open fees, the gap between the books' middles when it is against the trade, the books and the allowance
	ExitCost  decimal.NullDecimal `json:"exit_cost"`  // $ to close: close fees, the books and the allowance
	TotalCost decimal.NullDecimal `json:"total_cost"` // entry + exit

	// Of those, what walking the books adds (issue #176), and the allowance the
	// request's slippage_pct adds on each way.
	EntryDepthCost decimal.NullDecimal `json:"entry_depth_cost"` // the whole impact from the middle of each book, going in
	ExitDepthCost  decimal.NullDecimal `json:"exit_depth_cost"`  // and coming out
	AllowanceCost  decimal.Decimal     `json:"allowance_cost"`   // $ on the way in, and again on the way out

	// Depth is what the two books say, null when they could not be used.
	Depth       *PairDepth   `json:"depth"`
	DepthIssues []DepthIssue `json:"depth_issues"` // empty when the costs are complete
	// BestPricesOnly says that no order book was read (issue #393): the costs
	// are those of filling the whole size at the best prices, and what it takes
	// beyond them is in none of them. Left out when the books were read.
	BestPricesOnly bool `json:"best_prices_only,omitempty"`

	Funding8h   decimal.Decimal `json:"funding_8h"`   // $ funding P&L per 8h period
	FundingHold decimal.Decimal `json:"funding_hold"` // $ funding P&L over the hold period

	HoldHours decimal.Decimal `json:"hold_hours"` // effective hold period in hours

	BreakevenHours decimal.NullDecimal `json:"breakeven_hours"` // hours to recoup entry+exit cost from funding; -1 never

	LcmPnL  decimal.Decimal `json:"lcm_pnl"`  // $ P&L for one full LCM loop (funding only)
	NextPnL decimal.Decimal `json:"next_pnl"` // $ P&L for the next funding cycle
	PnlHold decimal.Decimal `json:"pnl_hold"` // $ P&L for the hold period of funding

	// Spread context — always present regardless of strategy.
	OpenSpreadPct decimal.Decimal `json:"open_spread_pct"` // current spread % at entry

	// 24h market context. There is none for the spread: that needs price
	// history, which is not stored (issue #172).
	FundingRange24h FundingRange24h `json:"funding_range_24h"` // what the pair paid per 8h over 24h

	// Timing for countdowns.
	NextFundingAt    *time.Time `json:"next_funding_at,omitempty"` // when the next funding payment occurs
	LcmDurationHours int        `json:"lcm_duration_hours"`        // LCM loop duration in hours

	// Both modes are always returned; the frontend switches display.
	CleanLoop      LoopSimulation `json:"clean_loop"`      // theoretical LCM-based loop with open/close fee rows
	HoldSimulation LoopSimulation `json:"hold_simulation"` // time-aware hold simulation with actual funding timings

	// Set only for a later entry (issue #366): HoldSimulation opens at EnterAt, and
	// EnterNow is the same trade opened now and closed at the same time. The costs
	// of both are those of the books as they are now. WaitingGainUsd is what the
	// later entry makes beyond the one now, null without the costs.
	EnterAt        *time.Time          `json:"enter_at,omitempty"`
	EnterNow       *LoopSimulation     `json:"enter_now,omitempty"`
	WaitingGainUsd decimal.NullDecimal `json:"waiting_gain_usd"`

	// RecentPayments is what the pair really paid at its latest payments.
	RecentPayments FundingRecent `json:"recent_payments"`

	// Deprecated: kept for backward compatibility. Use CleanLoop.Rows instead.
	LoopPayments []SimulationLoopPayment `json:"loop_payments"`
}

// FundingRange24h is what a pair paid, net, in each of the latest three whole
// 8-hour UTC buckets, as fractions, beside the net rate it has now (issue #170;
// internal/pkg/fundinghistory). The three are null when the stored history does
// not cover those buckets, and Missing says why.
type FundingRange24h struct {
	MinRate8h     decimal.NullDecimal `json:"min_rate_8h"`     // the worst bucket
	MaxRate8h     decimal.NullDecimal `json:"max_rate_8h"`     // the best bucket
	MeanRate8h    decimal.NullDecimal `json:"mean_rate_8h"`    // the average bucket
	CurrentRate8h decimal.Decimal     `json:"current_rate_8h"` // current 8h net rate
	Missing       []FundingMissing    `json:"missing"`         // empty when the three are set
}

// LoopSimulation represents a complete funding schedule with open/close fee
// bookends. It has no rows and no net when the costs are unknown.
type LoopSimulation struct {
	DurationHours decimal.Decimal     `json:"duration_hours"` // total duration (LCM or hold period)
	Rows          []SimulationRow     `json:"rows"`           // ordered rows: open fee, funding payments..., close fee
	NetPnlPct     decimal.NullDecimal `json:"net_pnl_pct"`    // total P&L % (fees + funding)
	NetPnlUsd     decimal.NullDecimal `json:"net_pnl_usd"`    // total P&L $ (fees + funding)
}

// SimulationRowKind identifies what type of event a simulation row represents.
type SimulationRowKind string

const (
	RowKindOpen    SimulationRowKind = "open"    // opening fees + slippage + spread cost
	RowKindFunding SimulationRowKind = "funding" // a funding payment
	RowKindClose   SimulationRowKind = "close"   // closing fees + slippage
)

// SimulationEvent is a single per-exchange event within a SimulationRow.
// Every row always has at least one event (1 leg or 2 simultaneous legs).
type SimulationEvent struct {
	ExchangeID string          `json:"exchange_id"`    // which exchange
	Side       PositionSide    `json:"side"`           // Long or Short
	Rate       decimal.Decimal `json:"rate,omitempty"` // rate as fraction: funding rate or taker fee
	PnlPct     decimal.Decimal `json:"pnl_pct"`        // P&L % for this event
	PnlUsd     decimal.Decimal `json:"pnl_usd"`        // P&L $ for this event
}

// SimulationRow is a summary row in the loop simulation table.
// It represents either a fee event (open/close) or a funding payment.
// The row carries aggregate totals; per-exchange breakdown is in Events.
// A row always has at least one event.
type SimulationRow struct {
	Kind          SimulationRowKind `json:"kind"`           // "open", "funding", or "close"
	Label         string            `json:"label"`          // human-readable label, e.g. "Open fees", "4h", "Close fees"
	AtHour        decimal.Decimal   `json:"at_hour"`        // hour offset (decimal for sub-hour precision)
	PnlPct        decimal.Decimal   `json:"pnl_pct"`        // P&L % for this row (negative for fees)
	PnlUsd        decimal.Decimal   `json:"pnl_usd"`        // P&L $ for this row
	CumulativePct decimal.Decimal   `json:"cumulative_pct"` // running total %
	CumulativeUsd decimal.Decimal   `json:"cumulative_usd"` // running total $
	At            *time.Time        `json:"at,omitempty"`   // absolute timestamp (only for hold-based rows)
	Events        []SimulationEvent `json:"events"`         // per-exchange breakdown (always ≥ 1)

	// Avoidable marks a net charge that closing before it would have avoided at a
	// better total: no payment after it, up to the end of the hold, makes up for
	// it (issue #366). Only funding rows of HoldSimulation are marked.
	Avoidable bool `json:"avoidable"`
}

// SimulationLoopPayment mirrors LoopPayment but includes USD P&L values
// computed from the position size.
// Deprecated: use SimulationRow in CleanLoop/HoldSimulation instead.
type SimulationLoopPayment struct {
	ExchangeID    string          `json:"exchange_id"`
	Side          PositionSide    `json:"side"`
	Rate          decimal.Decimal `json:"rate"`
	PaymentPct    decimal.Decimal `json:"payment_pct"`
	AtHour        int             `json:"at_hour"`
	Cumulative    decimal.Decimal `json:"cumulative"`
	PaymentUsd    decimal.Decimal `json:"payment_usd"`    // payment_pct * position_size
	CumulativeUsd decimal.Decimal `json:"cumulative_usd"` // cumulative * position_size
}
