package domain

import (
	"github.com/shopspring/decimal"
)

// ArbitrageType distinguishes between different arbitrage strategies.
type ArbitrageType string

const (
	ArbitrageTypeFunding ArbitrageType = "funding"
	ArbitrageTypeSpread  ArbitrageType = "spread"
)

// SpreadArbitrage holds price-spread-specific data for an arbitrage opportunity.
// The strategy: buy on the cheaper exchange and sell on the more expensive one,
// then wait for the spread to converge (prices to equalize).
type SpreadArbitrage struct {
	BuyExchangeID  string `json:"buy_exchange_id"`  // exchange with lower ask
	SellExchangeID string `json:"sell_exchange_id"` // exchange with higher bid

	BuyAsk  decimal.Decimal `json:"buy_ask"`  // ask price on buy exchange
	SellBid decimal.Decimal `json:"sell_bid"` // bid price on sell exchange

	// The other two prices of the pair, which closing uses: it sells on the buy
	// exchange at its bid and buys back on the sell exchange at its ask (issue
	// #236). They are served so that the exit spread can be rebuilt from what is
	// served, as it can for a funding opportunity.
	BuyBid  decimal.Decimal `json:"buy_bid"`  // bid price on buy exchange
	SellAsk decimal.Decimal `json:"sell_ask"` // ask price on sell exchange

	BuyQuote  QuoteTimes `json:"buy_quote"`  // times of that exchange's bid and ask (one ticker, one time)
	SellQuote QuoteTimes `json:"sell_quote"` // times of that exchange's bid and ask

	MidPrice  decimal.Decimal `json:"mid_price"`  // (buy_ask + sell_bid) / 2, the entry's midpoint
	SpreadPct decimal.Decimal `json:"spread_pct"` // (sell_bid - buy_ask) / mid_price * 100
	SpreadAbs decimal.Decimal `json:"spread_abs"` // sell_bid - buy_ask

	// What closing right now would cost (issue #236). ExitSpreadPct is measured
	// as ExitSpreadPct and a spread position's target and stop-loss are:
	// (sell_ask - buy_bid) over their midpoint, in percent, where positive is a
	// cost. BookRoundTripPct is spread_pct - exit_spread_pct, so never positive:
	// what opening and closing at once loses to the two books' widths, before
	// fees. Both are null for an opportunity stored before they were served.
	// Neither is in NetSpreadPct, and nothing ranks or recommends on them.
	ExitSpreadPct    decimal.NullDecimal `json:"exit_spread_pct"`
	BookRoundTripPct decimal.NullDecimal `json:"book_round_trip_pct"`

	// What can be traded on both legs at the touch, in USD, as for a funding
	// opportunity (FundingArbitrage.EntryTopUSD): going in buys at BuyAsk and
	// sells at SellBid, coming out sells at the buy exchange's bid and buys at
	// the sell exchange's ask. Null when a size it needs is unknown.
	EntryTopUSD decimal.NullDecimal `json:"entry_top_usd"`
	ExitTopUSD  decimal.NullDecimal `json:"exit_top_usd"`

	BuyVolume24h  decimal.Decimal `json:"buy_volume_24h"`
	SellVolume24h decimal.Decimal `json:"sell_volume_24h"`

	Fees         SpreadArbitrageFees `json:"fees"`
	NetSpreadPct decimal.Decimal     `json:"net_spread_pct"` // spread_pct - round_trip_fees_pct
}

// SpreadArbitrageFees contains fee estimates for opening and closing a spread
// arbitrage position (taker fees on both legs, each direction).
type SpreadArbitrageFees struct {
	BuyTakerFeePct   decimal.Decimal `json:"buy_taker_fee_pct"`   // taker fee on buy exchange (%)
	SellTakerFeePct  decimal.Decimal `json:"sell_taker_fee_pct"`  // taker fee on sell exchange (%)
	OpenFeesPct      decimal.Decimal `json:"open_fees_pct"`       // buy taker + sell taker (%)
	CloseFeesPct     decimal.Decimal `json:"close_fees_pct"`      // same (close is reverse trades)
	RoundTripFeesPct decimal.Decimal `json:"round_trip_fees_pct"` // open + close (%)
}

// SpreadSimulationRequest contains parameters for simulating a spread arbitrage trade.
type SpreadSimulationRequest struct {
	Symbol          string          `json:"symbol"`
	BuyExchangeID   string          `json:"buy_exchange_id"`
	SellExchangeID  string          `json:"sell_exchange_id"`
	PositionSize    decimal.Decimal `json:"position_size"`     // notional value in USD
	TargetSpreadPct decimal.Decimal `json:"target_spread_pct"` // expected exit spread (%), as ExitSpreadPct measures it
	SlippagePct     decimal.Decimal `json:"slippage_pct"`      // allowance beyond what the books say, in percent, each way
}

// SpreadSimulationResult contains the computed P&L simulation for a spread
// arbitrage opportunity.
type SpreadSimulationResult struct {
	PositionSize decimal.Decimal `json:"position_size"` // notional per side in USD

	EntrySpreadPct  decimal.Decimal `json:"entry_spread_pct"`  // current spread at entry
	TargetSpreadPct decimal.Decimal `json:"target_spread_pct"` // target spread at exit

	SpreadCapturePct decimal.Decimal `json:"spread_capture_pct"` // entry - target spread (%)
	SpreadCaptureUsd decimal.Decimal `json:"spread_capture_usd"` // spread capture in USD

	// The costs, the net and the break-even are null when the books could not say
	// what the size would fill at, and DepthIssues says why.
	EntryCost decimal.NullDecimal `json:"entry_cost"` // $ to open: fees, the books and the allowance
	ExitCost  decimal.NullDecimal `json:"exit_cost"`  // $ to close: the same
	TotalCost decimal.NullDecimal `json:"total_cost"` // entry + exit

	// Of those, what walking the books adds beyond the best prices, which both
	// spreads are already at (issue #176), and the allowance the request's
	// slippage_pct adds on each way.
	EntryDepthCost decimal.NullDecimal `json:"entry_depth_cost"`
	ExitDepthCost  decimal.NullDecimal `json:"exit_depth_cost"`
	AllowanceCost  decimal.Decimal     `json:"allowance_cost"`

	Depth       *PairDepth   `json:"depth"`
	DepthIssues []DepthIssue `json:"depth_issues"`
	// BestPricesOnly says that no order book was read, so that nothing beyond the
	// best prices is in the costs (issue #393). Left out when the books were read.
	BestPricesOnly bool `json:"best_prices_only,omitempty"`

	GrossPnl  decimal.Decimal     `json:"gross_pnl"`   // spread capture in USD
	NetPnl    decimal.NullDecimal `json:"net_pnl"`     // gross - total cost
	NetPnlPct decimal.NullDecimal `json:"net_pnl_pct"` // net P&L as % of position size

	BreakevenSpreadPct decimal.NullDecimal `json:"breakeven_spread_pct"` // spread at which P&L = 0 after costs
}
