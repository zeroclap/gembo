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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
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
// are what an ordinary linear perpetual must be: identified by the venue's own
// id, perpetual, linear, trading and not pre-market, with a positive contract
// size and amount step and fees present.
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
	if !mapped.AmountStep.IsPositive() {
		return fmt.Errorf("market %s: amount step must be positive, got %s", mapped.Symbol, mapped.AmountStep)
	}
	if raw.Taker == nil || raw.Maker == nil {
		return fmt.Errorf("market %s: missing taker/maker fee in raw response", mapped.Symbol)
	}
	if !mapped.AssetClass.Known() {
		return fmt.Errorf("market %s: asset class is unknown: %s", mapped.Symbol, assetClassHint)
	}
	if mapped.TradingStatus != domain.TradingStatusTrading {
		return fmt.Errorf("market %s: trading status is %q (venue status %q), want %q: %s",
			mapped.Symbol, mapped.TradingStatus, mapped.NativeStatus, domain.TradingStatusTrading, tradingStatusHint)
	}
	return nil
}

// tradingStatusHint says what an unknown trading status means and how to fix it.
const tradingStatusHint = "the venue's status or pre-market field is missing or holds a value ccxtutil.TradingStatusOf does not map, " +
	"so the contract pairs with nothing (issue #50); map the new value there"

// assetClassHint says what an unknown asset class means and how to fix it.
const assetClassHint = "the venue's category field is missing or holds a value ccxtutil.AssetClassOf does not map, " +
	"so the contract pairs with nothing (issue #29); map the new value there"

// AssetClassCoverage counts the active perpetuals of a FetchMarkets response
// that settle in the venue's asset (ccxtutil.SettleAssetOf) by the asset class
// Gembo maps for them: these are the contracts the arbitrage path can pair.
// unknown lists the venue's own ids of those whose class could not be mapped,
// sorted.
func AssetClassCoverage(exchangeID string, raw []ccxt.MarketInterface) (crypto, tradfi int, unknown []string) {
	now := time.Now().UTC()
	for _, m := range raw {
		active := m.Active != nil && *m.Active
		swap := m.Swap != nil && *m.Swap
		linear := m.Linear != nil && *m.Linear
		if !active || !swap || !linear || ccxtutil.DerefString(m.Settle) != ccxtutil.SettleAssetOf(exchangeID) {
			continue
		}
		switch ccxtutil.MapMarket(m, exchangeID, now).AssetClass {
		case domain.AssetClassCrypto:
			crypto++
		case domain.AssetClassTradFi:
			tradfi++
		default:
			unknown = append(unknown, ccxtutil.DerefString(m.Id))
		}
	}
	sort.Strings(unknown)
	return crypto, tradfi, unknown
}

// AssetClassReporter is the part of testing.TB that CheckAssetClasses needs.
type AssetClassReporter interface {
	Helper()
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
}

// CheckAssetClasses logs how a venue's active perpetuals split by asset
// class and fails the test if any has none. The class comes from a field each
// venue is free to extend, and a contract without one is silently left out of
// every opportunity, so a new value has to fail here, where it can be mapped,
// not go unnoticed in production.
func CheckAssetClasses(t AssetClassReporter, exchangeID string, raw []ccxt.MarketInterface) {
	t.Helper()
	crypto, tradfi, unknown := AssetClassCoverage(exchangeID, raw)
	asset := ccxtutil.SettleAssetOf(exchangeID)
	t.Logf("%s active %s perpetuals by asset class: %d crypto, %d tradfi, %d unknown", exchangeID, asset, crypto, tradfi, len(unknown))
	if len(unknown) == 0 {
		return
	}
	first := unknown
	if len(first) > 5 {
		first = first[:5]
	}
	t.Errorf("%s: %d active %s perpetuals have an unknown asset class (first %v): %s",
		exchangeID, len(unknown), asset, first, assetClassHint)
}

// TradingStatusCoverage counts the perpetuals of a FetchMarkets response that
// settle in the venue's asset, active or not, by the trading status Gembo maps for them, and lists the venue's
// own ids of those whose state could not be mapped, sorted. Inactive contracts
// are included on purpose: CCXT's active flag is the very thing the status
// replaces, so it cannot choose which contracts are checked.
func TradingStatusCoverage(exchangeID string, raw []ccxt.MarketInterface) (trading, preMarket, notTrading int, unknown []string) {
	now := time.Now().UTC()
	for _, m := range raw {
		swap := m.Swap != nil && *m.Swap
		linear := m.Linear != nil && *m.Linear
		if !swap || !linear || ccxtutil.DerefString(m.Settle) != ccxtutil.SettleAssetOf(exchangeID) {
			continue
		}
		switch ccxtutil.MapMarket(m, exchangeID, now).TradingStatus {
		case domain.TradingStatusTrading:
			trading++
		case domain.TradingStatusPreMarket:
			preMarket++
		case domain.TradingStatusNotTrading:
			notTrading++
		default:
			unknown = append(unknown, ccxtutil.DerefString(m.Id))
		}
	}
	sort.Strings(unknown)
	return trading, preMarket, notTrading, unknown
}

// CheckTradingStatuses logs how a venue's perpetuals split by trading
// status and fails the test if any has none. The state comes from fields each
// venue is free to extend, and a contract without one is left out of every
// opportunity, so a new value has to fail here, where it can be mapped, not go
// unnoticed in production. It also fails when a venue reports no ordinary
// trading contract at all, which would mean the mapping reads the wrong field.
func CheckTradingStatuses(t AssetClassReporter, exchangeID string, raw []ccxt.MarketInterface) {
	t.Helper()
	trading, preMarket, notTrading, unknown := TradingStatusCoverage(exchangeID, raw)
	asset := ccxtutil.SettleAssetOf(exchangeID)
	t.Logf("%s %s perpetuals by trading status: %d trading, %d pre-market, %d not trading, %d unknown",
		exchangeID, asset, trading, preMarket, notTrading, len(unknown))
	if trading == 0 {
		t.Errorf("%s: no %s perpetual maps to %q: %s", exchangeID, asset, domain.TradingStatusTrading, tradingStatusHint)
	}
	if len(unknown) == 0 {
		return
	}
	first := unknown
	if len(first) > 5 {
		first = first[:5]
	}
	t.Errorf("%s: %d %s perpetuals have an unknown trading status (first %v): %s",
		exchangeID, len(unknown), asset, first, tradingStatusHint)
}

// ValidatePrice asserts a raw CCXT ticker from a venue whose ticker stream
// carries prices and volumes but no top of book (Binance's miniTicker, Gate's
// futures.tickers): a symbol and a positive last price. Neither the book nor an
// exchange timestamp is asserted: a quote's age is the book stream's, because
// the adapters tie the merged SourceTime to the held bid/ask. ValidateBidAsk
// judges the book stream and ValidateMerged the result.
func ValidatePrice(raw ccxt.Ticker, mapped domain.Ticker) error {
	if mapped.Symbol == "" {
		return fmt.Errorf("ticker stream: missing symbol")
	}
	if !mapped.Price.IsPositive() {
		return fmt.Errorf("ticker stream %s: last price must be positive, got %s", mapped.Symbol, mapped.Price)
	}
	return nil
}

// ValidateTicker asserts a raw CCXT ticker from a venue whose single ticker
// stream carries the whole quote (OKX's tickers channel): symbol, exchange
// timestamp, a positive last price and a positive uncrossed bid/ask pair.
func ValidateTicker(raw ccxt.Ticker, mapped domain.Ticker) error {
	if err := validateStamped("ticker", raw, mapped); err != nil {
		return err
	}
	if !mapped.Price.IsPositive() {
		return fmt.Errorf("ticker %s: last price must be positive, got %s", mapped.Symbol, mapped.Price)
	}
	return validateBook("ticker", mapped.Symbol, mapped.Bid, mapped.Ask)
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

// MaxSettlementGap is the longest time a BTC or ETH perpetual goes without a
// funding settlement in a venue's history: 8 h, the longest interval in use for
// them, and the time a venue may take to publish one.
const MaxSettlementGap = 8*time.Hour + 15*time.Minute

// ValidateFundingHistory asserts what an adapter served for symbol from since
// through until: settlements of that venue and symbol, at whole seconds inside
// the window, oldest first and one per time, with rates within
// FundingRateSanityBound, and no stretch of the window longer than
// MaxSettlementGap without one. A history cut short at either end, by a page
// size the venue does not honour for one, fails the last rule.
func ValidateFundingHistory(rows []domain.FundingSettlement, exchangeID, symbol string, since, until time.Time) error {
	if len(rows) == 0 {
		return fmt.Errorf("funding history %s: no settlements from %s to %s", symbol, since.Format(time.RFC3339), until.Format(time.RFC3339))
	}
	previous := since
	for i, s := range rows {
		at := s.SettledAt.Format(time.RFC3339Nano)
		switch {
		case s.ExchangeID != exchangeID || s.Symbol != symbol:
			return fmt.Errorf("funding history %s: a settlement at %s is of %s %s", symbol, at, s.ExchangeID, s.Symbol)
		case s.SettledAt.Nanosecond() != 0:
			return fmt.Errorf("funding history %s: %s is not a whole second", symbol, at)
		case s.SettledAt.Before(since.Truncate(time.Second)) || s.SettledAt.After(until):
			return fmt.Errorf("funding history %s: a settlement at %s is outside the window", symbol, at)
		case i > 0 && !s.SettledAt.After(rows[i-1].SettledAt):
			return fmt.Errorf("funding history %s: %s does not follow %s", symbol, at, rows[i-1].SettledAt.Format(time.RFC3339))
		case s.Rate.Abs().GreaterThan(FundingRateSanityBound):
			return fmt.Errorf("funding history %s: rate %s at %s exceeds sanity bound %s", symbol, s.Rate, at, FundingRateSanityBound)
		case s.SettledAt.Sub(previous) > MaxSettlementGap:
			return fmt.Errorf("funding history %s: no settlement from %s to %s", symbol, previous.Format(time.RFC3339), at)
		}
		previous = s.SettledAt
	}
	if until.Sub(previous) > MaxSettlementGap {
		return fmt.Errorf("funding history %s: no settlement from %s to %s", symbol, previous.Format(time.RFC3339), until.Format(time.RFC3339))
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

// fixtureDir is where a venue's recording lives, relative to its package
// directory (the working directory of its tests).
var fixtureDir = filepath.Join("testdata", "fixtures")

// ErrNotRecorded is wrapped by the error Recorder.Save returns when it leaves
// the recording alone on purpose.
var ErrNotRecorded = errors.New("recording not written")

// TB is the part of testing.TB that Recorder.Add needs.
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
}

// Recorder collects the raw CCXT responses a venue's integration tests observed
// and writes them as its recording, under testdata/fixtures/ in the venue's
// package directory, for the replay e2e (issue #7) to consume without the
// network.
//
// It replaces a recording as a whole or not at all: only a run in which every
// test passed and every file was observed writes anything. A bad day at the
// exchange therefore cannot overwrite a good recording, in whole or in part,
// and the files of a recording always come from the same run.
type Recorder struct {
	files []string

	mu       sync.Mutex
	observed map[string][]byte
}

// NewRecorder returns a Recorder for a recording made of the named files.
func NewRecorder(files ...string) *Recorder {
	return &Recorder{files: files, observed: map[string][]byte{}}
}

// Add holds v, the raw CCXT responses for Symbols, as the recording's file name.
// Nothing is written until Save.
func (r *Recorder) Add(t TB, name string, v any) {
	t.Helper()
	if !slices.Contains(r.files, name) {
		t.Fatalf("fixture %s is not one of the recording's files %v", name, r.files)
		return
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal fixture %s: %v", name, err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observed[name] = append(b, '\n')
}

// Save writes the recording if the test run passed (exitCode 0) and Add was
// given every file. Otherwise it writes nothing and returns an error wrapping
// ErrNotRecorded that says why.
func (r *Recorder) Save(exitCode int) error {
	if exitCode != 0 {
		return fmt.Errorf("%w: the test run failed", ErrNotRecorded)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var missing []string
	for _, name := range r.files {
		if _, ok := r.observed[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: this run did not observe %s", ErrNotRecorded, strings.Join(missing, ", "))
	}

	if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
		return fmt.Errorf("venuetest create fixture dir: %w", err)
	}
	// Stage every file before replacing any, so that a failed write leaves the
	// previous recording whole.
	for _, name := range r.files {
		staged := filepath.Join(fixtureDir, name+".tmp")
		defer func() { _ = os.Remove(staged) }() // already gone once renamed
		if err := os.WriteFile(staged, r.observed[name], 0o644); err != nil {
			return fmt.Errorf("venuetest stage fixture %s: %w", name, err)
		}
	}
	for _, name := range r.files {
		path := filepath.Join(fixtureDir, name)
		if err := os.Rename(path+".tmp", path); err != nil {
			return fmt.Errorf("venuetest replace fixture %s: %w", name, err)
		}
	}
	return nil
}

// RunAndRecord runs a venue package's tests, saves the recording if they allow
// it, and returns the exit code. A venue's TestMain is
// os.Exit(venuetest.RunAndRecord(m, recorder)).
func RunAndRecord(m interface{ Run() int }, r *Recorder) int {
	code := m.Run()
	switch err := r.Save(code); {
	case err == nil:
		fmt.Printf("venuetest: recording written to %s: %s\n", fixtureDir, strings.Join(r.files, ", "))
	case errors.Is(err, ErrNotRecorded):
		fmt.Printf("venuetest: %v\n", err)
	default:
		fmt.Fprintf(os.Stderr, "venuetest: %v\n", err)
		return 1
	}
	return code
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
// ignored.
//
// The calls are driven as the adapters' watch loops drive them: ctx ends the
// observation even while a call is still blocked (a silent stream never
// returns), a retryable error is retried after an exponential backoff, and any
// other error ends the observation. The last watch error is remembered either
// way.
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
	// update without a timestamp cannot be told apart, so each one counts.
	type stamped struct {
		symbol string
		millis int64
	}
	seen := map[stamped]struct{}{}
	backoff := ccxtutil.InitialBackoff
	for ctx.Err() == nil && !obs.Done(want, min) {
		tickers, err := ccxtutil.WatchWithContext(ctx, watch)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			obs.LastErr = err
			if !ccxtutil.IsRetryable(err) {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = ccxtutil.NextBackoff(backoff, ccxtutil.MaxBackoff)
			continue
		}
		backoff = ccxtutil.InitialBackoff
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
	// Partial counts the emissions per symbol that held a book but were not yet
	// complete: the book can arrive before the price stream.
	Partial map[string]int
	// Unquoted holds one error for each emission without a positive, uncrossed
	// book before the first complete quote. An adapter publishes nothing for a
	// symbol until its book has arrived (issue #31).
	Unquoted []error
	// Regressions holds one error for each emission that lost a quote the
	// symbol had already completed. That is a merge bug, never a venue quirk.
	Regressions []error
	// Quotes are the complete quotes counted in Valid, in order.
	Quotes []domain.Ticker
}

// ObserveMerged reads domain tickers from ch until every symbol in want has min
// complete quotes or ctx ends. It also checks the merge: every emission carries
// a book, and once a symbol has produced a complete quote, no later emission
// may be incomplete.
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
			err := ValidateMerged(t)
			switch {
			case err == nil:
				obs.Valid[t.Symbol]++
				obs.Quotes = append(obs.Quotes, t)
			case obs.Valid[t.Symbol] > 0:
				obs.Regressions = append(obs.Regressions, fmt.Errorf("after %d complete quotes: %w", obs.Valid[t.Symbol], err))
			default:
				if bookErr := validateBook("merged ticker", t.Symbol, t.Bid, t.Ask); bookErr != nil {
					obs.Unquoted = append(obs.Unquoted, bookErr)
				} else {
					obs.Partial[t.Symbol]++
				}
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

// InfoValue returns, as text, what the exchange sent under key in a funding
// row's raw response, or "" if it sent nothing.
func InfoValue(raw ccxt.FundingRate, key string) string {
	info, _ := raw.Info.(map[string]any)
	if v, ok := info[key]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// DroppedIntervals checks the other half of IntervalCoverage: that mapping lost
// no interval the exchange reported. reported returns what the exchange sent
// for a row, "" if it sent nothing. The result names, as "symbol (value)",
// every row that has such a value and still maps to an unknown interval.
func DroppedIntervals(rows map[string]ccxt.FundingRate,
	reported func(ccxt.FundingRate) string,
	mapRate func(ccxt.FundingRate) domain.FundingRate,
) []string {
	var dropped []string
	for symbol, raw := range rows {
		if value := reported(raw); value != "" && !mapRate(raw).HasKnownInterval() {
			dropped = append(dropped, fmt.Sprintf("%s (%s)", symbol, value))
		}
	}
	sort.Strings(dropped)
	return dropped
}
