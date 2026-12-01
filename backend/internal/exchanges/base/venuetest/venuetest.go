// Package venuetest holds what the per-venue public API integration tests share
// (issues #5 and #27): the assertions that a raw CCXT response and its Gembo
// domain mapping must satisfy, and the recorder that writes the raw responses
// the replay e2e consumes (internal/exchanges/replay).
//
// The validators return descriptive errors instead of calling testing.T, so the
// live integration tests (build tag "integration", they dial the network) and
// the doctored-response tests in this package (no network, part of `go test
// ./...`) assert the very same rules.
//
// It is a test helper: no binary imports it. Bybit's own validators predate it
// and still live in internal/exchanges/bybit/validate_test.go.
package venuetest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// Symbols are the instruments every venue's integration tests must observe.
// They are the e2e's default required symbols (internal/e2epublic.DefaultSymbols).
var Symbols = []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}

// FundingRateSanityBound is a conservative upper bound on the absolute value of
// a perpetual funding rate per interval. Real BTC/ETH rates sit well under 1%;
// this only catches gross corruption (a misplaced decimal point, wrong units),
// not legitimate volatility.
var FundingRateSanityBound = decimal.NewFromFloat(0.05)

// ValidateMarket asserts that a raw CCXT market and its domain.Market mapping
// are what a linear perpetual must be: identified by the venue's own id,
// perpetual, linear, with a positive contract size and fees present.
func ValidateMarket(raw ccxt.MarketInterface, mapped domain.Market) error {
	if mapped.Symbol == "" {
		return fmt.Errorf("market: missing symbol")
	}
	if raw.Id == nil || *raw.Id == "" {
		return fmt.Errorf("market %s: missing native id in raw response", mapped.Symbol)
	}
	if mapped.MarketType != domain.MarketTypePerpetual {
		return fmt.Errorf("market %s: expected perpetual market type, got %q", mapped.Symbol, mapped.MarketType)
	}
	if raw.Linear == nil || !*raw.Linear {
		return fmt.Errorf("market %s: expected a linear contract", mapped.Symbol)
	}
	if !mapped.ContractSize.IsPositive() {
		return fmt.Errorf("market %s: contract size must be positive, got %s", mapped.Symbol, mapped.ContractSize)
	}
	if raw.Taker == nil || raw.Maker == nil {
		return fmt.Errorf("market %s: missing taker/maker fee in raw response", mapped.Symbol)
	}
	return nil
}

// ValidatePrice asserts a raw CCXT ticker from a venue whose ticker stream
// carries prices and volumes but no top of book (Binance's miniTicker, Gate's
// futures.tickers): a symbol and a positive last price. Neither the book nor an
// exchange timestamp is asserted. Gate's price stream has no timestamp at all
// (CCXT reads "t", which only its book stream carries), and a quote's age is
// the book stream's anyway: the adapters tie the merged SourceTime to the held
// bid/ask. ValidateBidAsk judges the book stream and ValidateMerged the result.
func ValidatePrice(raw ccxt.Ticker, mapped domain.Ticker) error {
	if mapped.Symbol == "" {
		return fmt.Errorf("ticker stream: missing symbol")
	}
	if !mapped.Price.IsPositive() {
		return fmt.Errorf("ticker stream %s: last price must be positive, got %s", mapped.Symbol, mapped.Price)
	}
	return nil
}

// ValidateBidAsk asserts a raw CCXT ticker from a venue's book stream
// (WatchBidsAsks): symbol, exchange timestamp, and a positive uncrossed
// bid/ask pair.
func ValidateBidAsk(raw ccxt.Ticker, mapped domain.Ticker) error {
	if err := validateStamped("bid/ask stream", raw, mapped); err != nil {
		return err
	}
	return validateBook("bid/ask stream", mapped.Symbol, mapped.Bid, mapped.Ask)
}

// ValidateMerged asserts a domain.Ticker as an adapter emits it after merging
// its ticker and bid/ask streams: a usable quote with a price and a source
// time. Partial emissions, such as the first one before the book stream has
// delivered, fail this; callers decide whether a partial one is expected.
func ValidateMerged(t domain.Ticker) error {
	if t.Symbol == "" {
		return fmt.Errorf("merged ticker: missing symbol")
	}
	if t.SourceTime.IsZero() {
		return fmt.Errorf("merged ticker %s: missing source time", t.Symbol)
	}
	if !t.Price.IsPositive() {
		return fmt.Errorf("merged ticker %s: last price must be positive, got %s", t.Symbol, t.Price)
	}
	return validateBook("merged ticker", t.Symbol, t.Bid, t.Ask)
}

// ValidateFundingRate asserts a raw CCXT funding rate and its
// domain.FundingRate mapping: a known interval (never guessed), a next funding
// time in the future, and a rate within FundingRateSanityBound.
func ValidateFundingRate(raw ccxt.FundingRate, mapped domain.FundingRate, now time.Time) error {
	if mapped.Symbol == "" {
		return fmt.Errorf("funding rate: missing symbol")
	}
	if mapped.IntervalHours <= 0 {
		return fmt.Errorf("funding rate %s: unknown funding interval (raw interval=%q)", mapped.Symbol, ccxtutil.DerefString(raw.Interval))
	}
	return ValidateFundingRateValue(mapped, now)
}

// ValidateFundingRateValue is ValidateFundingRate without the interval: the
// next funding time must be in the future and the rate within
// FundingRateSanityBound. It judges the rows of a venue whose rate call does
// not report an interval (Binance's premium index), before the interval is
// filled in from the call that does.
func ValidateFundingRateValue(mapped domain.FundingRate, now time.Time) error {
	if mapped.Symbol == "" {
		return fmt.Errorf("funding rate: missing symbol")
	}
	if mapped.NextFundingTime.IsZero() || !mapped.NextFundingTime.After(now) {
		return fmt.Errorf("funding rate %s: next funding time %s is not after now (%s)", mapped.Symbol, mapped.NextFundingTime, now)
	}
	if mapped.Rate.Abs().GreaterThan(FundingRateSanityBound) {
		return fmt.Errorf("funding rate %s: rate %s exceeds sanity bound %s", mapped.Symbol, mapped.Rate, FundingRateSanityBound)
	}
	return nil
}

func validateStamped(what string, raw ccxt.Ticker, mapped domain.Ticker) error {
	if mapped.Symbol == "" {
		return fmt.Errorf("%s: missing symbol", what)
	}
	if raw.Timestamp == nil || *raw.Timestamp == 0 {
		return fmt.Errorf("%s %s: missing exchange timestamp in raw response", what, mapped.Symbol)
	}
	return nil
}

func validateBook(what, symbol string, bid, ask decimal.Decimal) error {
	if !bid.IsPositive() {
		return fmt.Errorf("%s %s: bid must be positive, got %s", what, symbol, bid)
	}
	if !ask.IsPositive() {
		return fmt.Errorf("%s %s: ask must be positive, got %s", what, symbol, ask)
	}
	if !bid.LessThan(ask) {
		return fmt.Errorf("%s %s: crossed quote, bid %s is not less than ask %s", what, symbol, bid, ask)
	}
	return nil
}

// TB is the part of testing.TB that WriteFixture needs.
type TB interface {
	Helper()
	Failed() bool
	Logf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// WriteFixture records v, the raw CCXT responses for Symbols, as
// testdata/fixtures/<name> in the calling test's package directory, for the
// replay e2e (issue #7) to consume without the network.
//
// A test that has already failed records nothing: a fixture must only ever be
// a response that passed the validators, so a bad day at the exchange cannot
// overwrite a good recording and quietly make the replay e2e agree with it.
func WriteFixture(t TB, name string, v any) {
	t.Helper()
	if t.Failed() {
		t.Logf("fixture %s not recorded: the test failed", name)
		return
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal fixture %s: %v", name, err)
	}
	path := filepath.Join("testdata", "fixtures", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir fixture dir for %s: %v", name, err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatalf("write fixture %s: %v", name, err)
	}
}

// Observation is what Observe saw on one raw CCXT watch stream.
type Observation struct {
	// Valid counts the updates per symbol that passed validation.
	Valid map[string]int
	// First is the first valid raw update per symbol: what gets recorded.
	First map[string]ccxt.Ticker
	// Invalid holds one error per update that failed validation, in order.
	Invalid []error
	// LastErr is the last error the watch call itself returned, if any.
	LastErr error
}

// Done reports whether every wanted symbol has at least min valid updates.
func (o *Observation) Done(want []string, min int) bool {
	for _, s := range want {
		if o.Valid[s] < min {
			return false
		}
	}
	return true
}

// Shortfalls describes each wanted symbol with fewer than min valid updates,
// naming the last watch error when there was one.
func (o *Observation) Shortfalls(stream string, want []string, min int, window time.Duration) []string {
	var out []string
	for _, s := range want {
		if o.Valid[s] >= min {
			continue
		}
		msg := fmt.Sprintf("%s %s: got %d valid updates in %s, want >= %d", stream, s, o.Valid[s], window, min)
		if o.LastErr != nil {
			msg = fmt.Sprintf("%s (last watch error: %v)", msg, o.LastErr)
		}
		out = append(out, msg)
	}
	return out
}

// Observe calls watch until every symbol in want has min valid updates or ctx
// ends. watch is one CCXT call, exactly as the adapter makes it (Gate watches
// one symbol per call, Binance returns the whole market), and validate judges
// each distinct update for a wanted symbol; updates for other symbols are
// ignored. A
// watch error is remembered and the call repeated until ctx ends, as the
// adapters' retry loops do.
func Observe(
	ctx context.Context,
	want []string,
	min int,
	watch func() (ccxt.Tickers, error),
	validate func(ccxt.Ticker) (symbol string, err error),
) *Observation {
	wanted := make(map[string]struct{}, len(want))
	for _, s := range want {
		wanted[s] = struct{}{}
	}
	obs := &Observation{Valid: map[string]int{}, First: map[string]ccxt.Ticker{}}
	// An update counts once per exchange timestamp: a call that hands back its
	// cached ticker again must not satisfy "N updates" with one old quote. An
	// update without a timestamp (Gate's price stream) cannot be told apart, so
	// each one counts.
	type stamped struct {
		symbol string
		millis int64
	}
	seen := map[stamped]struct{}{}
	for ctx.Err() == nil && !obs.Done(want, min) {
		tickers, err := watch()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			obs.LastErr = err
			continue
		}
		for _, raw := range tickers.Tickers {
			if raw.Symbol == nil {
				continue
			}
			if _, ok := wanted[*raw.Symbol]; !ok {
				continue
			}
			if raw.Timestamp != nil && *raw.Timestamp != 0 {
				key := stamped{*raw.Symbol, *raw.Timestamp}
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			symbol, err := validate(raw)
			if err != nil {
				obs.Invalid = append(obs.Invalid, err)
				continue
			}
			if _, ok := obs.First[symbol]; !ok {
				obs.First[symbol] = raw
			}
			obs.Valid[symbol]++
		}
	}
	return obs
}

// MergedObservation is what ObserveMerged saw on an adapter's Tickers channel.
type MergedObservation struct {
	// Valid counts the complete quotes per symbol.
	Valid map[string]int
	// Partial counts the emissions per symbol that were not yet a complete
	// quote. A live adapter emits one after each of its streams, so the first
	// emissions of a symbol can legitimately be price-only or book-only (the
	// baseline's bid=0 ask=0 Binance ticker and price=0 Gate ticker, issue #1).
	// It is evidence for the venue-quality work (#31), not a failure.
	Partial map[string]int
	// Regressions holds one error for each emission that lost a quote the
	// symbol had already completed. That is a merge bug, never a venue quirk.
	Regressions []error
}

// ObserveMerged reads domain tickers from ch until every symbol in want has min
// complete quotes or ctx ends. It also checks the merge: once a symbol has
// produced a complete quote, no later emission may be incomplete.
func ObserveMerged(ctx context.Context, ch <-chan domain.Ticker, want []string, min int) *MergedObservation {
	wanted := make(map[string]struct{}, len(want))
	for _, s := range want {
		wanted[s] = struct{}{}
	}
	obs := &MergedObservation{Valid: map[string]int{}, Partial: map[string]int{}}
	done := func() bool {
		for _, s := range want {
			if obs.Valid[s] < min {
				return false
			}
		}
		return true
	}
	for !done() {
		select {
		case <-ctx.Done():
			return obs
		case t, ok := <-ch:
			if !ok {
				return obs
			}
			if _, ok := wanted[t.Symbol]; !ok {
				continue
			}
			if err := ValidateMerged(t); err == nil {
				obs.Valid[t.Symbol]++
			} else if obs.Valid[t.Symbol] > 0 {
				obs.Regressions = append(obs.Regressions, fmt.Errorf("after %d complete quotes: %w", obs.Valid[t.Symbol], err))
			} else {
				obs.Partial[t.Symbol]++
			}
		}
	}
	return obs
}

// Shortfalls describes each wanted symbol with fewer than min complete quotes.
func (o *MergedObservation) Shortfalls(want []string, min int, window time.Duration) []string {
	var out []string
	for _, s := range want {
		if o.Valid[s] < min {
			out = append(out, fmt.Sprintf("merged ticker %s: got %d complete quotes in %s (%d partial), want >= %d",
				s, o.Valid[s], window, o.Partial[s], min))
		}
	}
	return out
}

// IntervalCoverage counts funding rows by whether the venue's funding interval
// is known after mapping. The rule is the product's: IntervalHours 0 is
// unknown and nothing downstream may normalize it. The counts are evidence
// (the e2e README's "known / explicitly unknown"), not a pass criterion.
func IntervalCoverage(rates []domain.FundingRate) (known, unknown int, unknownSymbols []string) {
	for _, r := range rates {
		if r.IntervalHours > 0 {
			known++
			continue
		}
		unknown++
		unknownSymbols = append(unknownSymbols, r.Symbol)
	}
	sort.Strings(unknownSymbols)
	return known, unknown, unknownSymbols
}
