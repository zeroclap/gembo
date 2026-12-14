package domain

import (
	"errors"
	"fmt"
	"time"
)

// Default quote-quality thresholds.
//
// DefaultMaxTickerAge was confirmed on live public data from Bybit, Binance,
// Gate and OKX (issue #31, which holds the measurements). Binance sets its
// floor: the all-book-tickers stream pushes a contract at most once every 5 s,
// so even a busy contract's healthy quote is up to that old plus delivery, and a
// lower limit would refuse good quotes. BTC and ETH on the other three are normally under 1 s old.
// Across a whole exchange many quotes are older than the limit without anything
// being broken: a quiet contract gets no new book (Gate sends one only when it
// changes), so its quote ages while the connection is healthy.
//
// Measure with `make e2e-public EXCHANGE=<venue>`, which prints the age
// distributions.
//
// Rollout: tickers written before source_time existed fail Validate until the
// collectors rewrite them (Redis TTL is 60 s, so they age out on their own);
// deploy the collectors before the worker and API. Legacy funding rows
// (no TTL) lack fetched_at, so FundingRate falls back to updated_at, which
// carried the same local poll time; they are judged by their real age.
const (
	DefaultMaxTickerAge  = 10 * time.Second
	DefaultMaxFundingAge = 150 * time.Second // 2.5x the 60 s funding poll SLA
	DefaultMaxFutureSkew = 2 * time.Second
	// DefaultMaxBookAge is for order books (issue #176), which need a longer
	// limit than quotes: Binance's and Bybit's time on a book is that of its
	// last change, not of the reply. Of Binance's 100 least-traded USDT
	// perpetuals, 9 had not changed for 10 s on a fresh read, the oldest for
	// 43 s (measured on #162, 2026-12-13).
	DefaultMaxBookAge = 60 * time.Second
)

// Reasons a ticker is invalid or, for ErrStaleQuote, valid but too old to use.
var (
	ErrNonPositiveBid = errors.New("bid must be > 0")
	ErrNonPositiveAsk = errors.New("ask must be > 0")
	ErrCrossedQuote   = errors.New("bid must be < ask")
	ErrMissingSource  = errors.New("source time missing")
	ErrSourceInFuture = errors.New("source time in the future beyond skew tolerance")
	ErrStaleQuote     = errors.New("quote is stale")
)

// QualityPolicy holds the thresholds used to validate and flag quotes.
type QualityPolicy struct {
	MaxTickerAge  time.Duration // max source→now age before a ticker is stale
	MaxFundingAge time.Duration // max fetch→now age before a funding rate is stale
	MaxFutureSkew time.Duration // tolerated source-clock lead over local clock
	MaxBookAge    time.Duration // max source→now age of an order book before it is refused
}

// DefaultQualityPolicy returns the default thresholds.
func DefaultQualityPolicy() QualityPolicy {
	return QualityPolicy{
		MaxTickerAge:  DefaultMaxTickerAge,
		MaxFundingAge: DefaultMaxFundingAge,
		MaxFutureSkew: DefaultMaxFutureSkew,
		MaxBookAge:    DefaultMaxBookAge,
	}
}

// Validate returns nil if the ticker is structurally valid at now: positive
// bid and ask, bid < ask, and a source time that is present and not in the
// future beyond the skew tolerance.
func (t Ticker) Validate(now time.Time, p QualityPolicy) error {
	if !t.Bid.IsPositive() {
		return ErrNonPositiveBid
	}
	if !t.Ask.IsPositive() {
		return ErrNonPositiveAsk
	}
	if !t.Bid.LessThan(t.Ask) {
		return ErrCrossedQuote
	}
	if t.SourceTime.IsZero() {
		return ErrMissingSource
	}
	if t.SourceTime.After(now.Add(p.MaxFutureSkew)) {
		return ErrSourceInFuture
	}
	return nil
}

// SourceAge is the age of the ticker at now, measured from exchange time.
// It is zero when the source time is missing.
func (t Ticker) SourceAge(now time.Time) time.Duration {
	if t.SourceTime.IsZero() {
		return 0
	}
	return now.Sub(t.SourceTime)
}

// IsStale reports whether the ticker's source age exceeds MaxTickerAge.
// A ticker without a source time is never reported stale here; it fails
// Validate instead.
func (t Ticker) IsStale(now time.Time, p QualityPolicy) bool {
	return !t.SourceTime.IsZero() && t.SourceAge(now) > p.MaxTickerAge
}

// CheckUsable returns nil if the ticker is valid and fresh enough for arbitrage,
// and otherwise why it is not.
func (t Ticker) CheckUsable(now time.Time, p QualityPolicy) error {
	if err := t.Validate(now, p); err != nil {
		return err
	}
	if t.IsStale(now, p) {
		return fmt.Errorf("%w: %s old, the limit is %s",
			ErrStaleQuote, t.SourceAge(now).Round(time.Millisecond), p.MaxTickerAge)
	}
	return nil
}

// Usable reports whether the ticker is valid and fresh enough for arbitrage.
func (t Ticker) Usable(now time.Time, p QualityPolicy) bool {
	return t.CheckUsable(now, p) == nil
}

// fetchTime is when the funding rate was polled locally. Rows written before
// fetched_at existed carry the same value in updated_at.
func (f FundingRate) fetchTime() time.Time {
	if f.FetchedAt.IsZero() {
		return f.UpdatedAt
	}
	return f.FetchedAt
}

// FetchAge is the age of the funding rate at now, measured from fetch time.
// It is zero when no fetch time is recorded.
func (f FundingRate) FetchAge(now time.Time) time.Duration {
	ft := f.fetchTime()
	if ft.IsZero() {
		return 0
	}
	return now.Sub(ft)
}

// IsStale reports whether the funding rate was fetched longer ago than
// MaxFundingAge. A missing fetch time is stale.
func (f FundingRate) IsStale(now time.Time, p QualityPolicy) bool {
	return f.fetchTime().IsZero() || f.FetchAge(now) > p.MaxFundingAge
}
