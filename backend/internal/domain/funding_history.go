package domain

import "time"

// FundingHistorySpan is one successful read of a contract's funding history:
// what the venue paid from Since through Until, on its way into storage.
type FundingHistorySpan struct {
	ExchangeID  string
	Symbol      string
	Since       time.Time
	Until       time.Time
	Settlements []FundingSettlement // those the venue published in the span, possibly none
	ListedAt    time.Time           // when the venue listed the contract; zero if unknown
	TrimBefore  time.Time           // stored settlements older than this are dropped
}

// FundingCoverage says how much of one contract's funding history is stored.
// The stored settlements are complete from From through Through: a time in that
// span with no settlement had none. Outside it nothing is known.
type FundingCoverage struct {
	ExchangeID string    `json:"exchange_id"`
	Symbol     string    `json:"symbol"`
	From       time.Time `json:"from"`
	Through    time.Time `json:"through"` // the last successful read; zero if none has succeeded
	// ListedAt is set when the venue listed the contract after From: there is
	// nothing before it to have read.
	ListedAt        time.Time `json:"listed_at"`
	NewestSettledAt time.Time `json:"newest_settled_at"` // zero if none is stored
	LastError       string    `json:"last_error"`        // of the last read, when it failed
	LastErrorAt     time.Time `json:"last_error_at"`
}

// FundingHistoryStatus is how far the funding history of one venue's contracts
// has come, as market-data-collector reports it. Complete, Pending and Errors
// add up to Tracked.
type FundingHistoryStatus struct {
	ExchangeID string `json:"exchange_id"`
	Tracked    int    `json:"tracked"`
	Complete   int    `json:"complete"` // the last read succeeded
	Pending    int    `json:"pending"`  // not yet read
	Errors     int    `json:"errors"`   // the last read failed
	// NewestSettlementAt is the newest settlement stored for any contract; zero
	// if none is.
	NewestSettlementAt time.Time `json:"newest_settlement_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}
