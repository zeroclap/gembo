package e2epublic

import (
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// Area groups violations by what was being checked.
const (
	AreaMarkets  = "markets"
	AreaTickers  = "tickers"
	AreaFunding  = "funding"
	AreaHistory  = "history"
	AreaReadback = "readback"
	AreaStack    = "stack"
	// AreaOpportunities is what arbitrage-worker built from several venues'
	// data and the API serves (issue #238).
	AreaOpportunities = "opportunities"
)

// Violation kinds. A kind is a stable short code; Detail carries one example.
const (
	KindMarketMissing  = "market_missing"
	KindMarketInactive = "market_inactive"
	KindMarketState    = "market_not_trading"
	KindMarketType     = "market_not_perpetual"
	KindIdentity       = "identity_mismatch"
	KindContractSize   = "contract_size_missing"
	KindAmountStep     = "amount_step_missing"
	KindFees           = "fees_missing"

	KindTickerMissing  = "ticker_missing"
	KindTickerTooFew   = "ticker_too_few"
	KindBidNotPositive = "bid_not_positive"
	KindAskNotPositive = "ask_not_positive"
	KindCrossed        = "crossed_quote"
	KindNoSourceTime   = "source_time_missing"
	KindSourceFuture   = "source_time_in_future"
	KindStale          = "stale"
	KindFlagMismatch   = "api_flag_mismatch"
	KindChangeMissing  = "change_24h_missing"
	KindChangeBounds   = "change_24h_out_of_bounds"
	KindSizeMissing    = "top_of_book_size_missing"
	KindSizeBounds     = "top_of_book_value_out_of_bounds"

	KindFundingMissing  = "funding_missing"
	KindIntervalUnknown = "interval_unknown"
	KindNextTimeMissing = "next_funding_missing"
	KindNextTimePast    = "next_funding_in_past"
	KindNextBeyond      = "next_funding_beyond_interval"
	KindFundingStale    = "funding_stale"
	KindFundingFuture   = "funding_fetched_in_future"
	KindRateOutOfBounds = "rate_out_of_bounds"
	KindHalfKnown       = "funding_half_known"

	KindHistoryError   = "history_error"
	KindHistoryMissing = "history_missing"
	KindHistoryOrder   = "history_out_of_order"
	KindHistoryWindow  = "history_outside_window"
	KindHistoryGap     = "history_gap"
	KindHistoryDiffers = "history_differs"
	// Of what the collector stored and reported.
	KindHistoryNotStored = "history_not_stored"
	KindHistoryStatus    = "history_status"

	KindReadbackMismatch    = "readback_mismatch"
	KindReadbackUnavailable = "readback_unavailable"

	// Of the opportunities of a run of several venues (issue #238).
	KindOpportunityMissing   = "opportunity_missing"
	KindOpportunityMalformed = "opportunity_malformed"
	KindOpportunityQuote     = "opportunity_quote_invalid"
	KindEntrySpread          = "entry_spread_mismatch"
	KindExitSpreadMissing    = "exit_spread_missing"
	KindExitSpread           = "exit_spread_mismatch"
	KindExitNotWider         = "exit_not_wider_than_entry"
	KindBookRTMissing        = "book_round_trip_missing"
	KindBookRT               = "book_round_trip_mismatch"
	KindQuoteLag             = "quote_lag"
	KindQuoteLagUnmeasured   = "quote_lag_unmeasured"

	KindAPIError      = "api_error"
	KindProcessExited = "process_exited"
)

// Violation is one way the data failed a check. Identical violations
// (same Area, Symbol and Kind) are merged in a Report and counted.
type Violation struct {
	Area   string
	Symbol string // empty for exchange-wide or stack violations
	Kind   string
	Detail string // an example, from the first occurrence
	Count  int    // occurrences; 0 is treated as 1
}

// TickerView is a ticker as the API serves it: the stored ticker plus the
// quality flags the API computed.
type TickerView struct {
	domain.Ticker
	AgeMs         int64  `json:"age_ms"`
	Stale         bool   `json:"stale"`
	Valid         bool   `json:"valid"`
	Usable        bool   `json:"usable"`
	InvalidReason string `json:"invalid_reason"`
}

// FundingView is a funding rate as the API serves it.
type FundingView struct {
	domain.FundingRate
	AgeMs int64 `json:"age_ms"`
	Stale bool  `json:"stale"`
}

// TickerObs is one API reading of a required symbol's ticker.
type TickerObs struct {
	Symbol string    // the requested symbol
	At     time.Time // local time the response was received
	View   TickerView
}

// FundingObs is one API reading of a required symbol's funding rate.
type FundingObs struct {
	Symbol string
	At     time.Time
	View   FundingView
}

// Totals are exchange-wide counts read at the end of the window. They are
// evidence, not requirements, except where noted in Evaluate.
type Totals struct {
	Markets        int
	Tickers        int
	TickersValid   int // structurally valid with a source time
	TickersStale   int
	TickersInvalid int
	// TickerAges are the ages of the structurally valid tickers, fresh or
	// stale, at the reading: the measurement max_ticker_age is judged by
	// (issue #31).
	TickerAges []time.Duration
	// TickerFaults counts the invalid tickers by violation kind. A ticker with
	// two faults counts under both.
	TickerFaults     map[string]int
	Funding          int
	FundingKnown     int // interval and next funding time known
	FundingUnknown   int // interval explicitly unknown (interval_hours == 0)
	FundingHalfKnown int // interval known but next funding time missing

	// FundingUnknown split by what the market list says about the row's symbol.
	// The rest of FundingUnknown is dated or inactive contracts.
	FundingUnknownActive   int      // active perpetuals: a gap in interval coverage
	FundingUnknownUnlisted int      // symbols absent from the market list
	UnknownActiveSymbols   []string // examples of FundingUnknownActive, at most maxExamples
}

// ReadbackResult records one API-versus-store comparison.
type ReadbackResult struct {
	Kind     string // "market", "ticker" or "funding"
	Symbol   string
	Attempts int
	Equal    bool
	Err      string // why the comparison could not be made
	Diff     []string
}

// Data is everything observed during a run, ready to be judged.
type Data struct {
	Markets      map[string]*domain.Market // API view of each required symbol; nil value = missing
	Tickers      map[string][]TickerObs
	TickerMisses map[string]int // polls answered 404, per symbol
	Funding      map[string][]FundingObs
	FundingMiss  map[string]int
	History      HistoryData
	Stored       StoredHistory
	Totals       Totals
	TotalsErr    string
	Readback     []ReadbackResult
	APIErrors    []string // non-404 request failures, capped
	APIErrCount  int
	Polls        int
	// Extra holds violations found while gathering data, e.g. an exited
	// process or half-known funding rows across the whole exchange.
	Extra []Violation
}
