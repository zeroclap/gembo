// Package e2epublic is the engine behind `make e2e-public` (issue #7): it
// starts Redis, market-data-collector and api with no exchange or account
// credentials, lets public market data flow for a bounded window, and checks
// what the API serves.
//
// It answers one question for an operator and for CI: is the exchange's
// perpetual market data (markets, top-of-book tickers, funding rates) correct
// and fresh right now? Anything missing, stale, invalid or unknown fails the
// run. See cmd/e2e-public for usage.
//
// The package is split so the judgement is testable without processes:
//
//   - check.go, evaluate.go, report.go: pure rules over observations.
//   - api.go, observe.go: read the API and the store, and cross-check them.
//   - stack.go, run.go: start and stop the processes, tie it all together.
//
// A run of several venues with arbitrage-worker beside the collector checks the
// opportunities the API serves (issue #238): opportunities.go holds its rules,
// opportunities_run.go reads the API and runs it, and opportunities_report.go
// prints its evidence in the same block as a venue's.
package e2epublic

import (
	"fmt"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// Defaults for a run. The age thresholds are the product's quote-quality
// policy (internal/domain/quote_quality.go) so the e2e judges data by the same
// rule the API and the arbitrage worker apply. Every run prints the observed age
// distributions, so a change at a venue shows against that threshold.
const (
	DefaultMinTickers   = 5
	DefaultPollInterval = 200 * time.Millisecond

	// fundingRateBound is a coarse sanity bound on |funding rate| per interval
	// (5%). Real BTC/ETH rates are far below 1%; this only catches gross
	// corruption such as wrong units or a misplaced decimal point.
	fundingRateBound = 0.05

	// change24hBound is a coarse sanity bound, in percent, on the 24 h change
	// of a required symbol. BTC and ETH do not move this far in a day; the
	// baseline's mixed-unit value of 370 does (issue #31).
	change24hBound = 50

	// minTopOfBookUSD and maxTopOfBookUSD bound what rests at the best bid or
	// ask of a required symbol (issue #174). The smallest order is worth a few
	// dollars and no venue holds tens of millions of BTC or ETH at one price: a
	// size in contracts served as base units is 100 (OKX) or 10,000 (Gate)
	// times too large.
	minTopOfBookUSD = 1
	maxTopOfBookUSD = 50_000_000

	// fundingIntervalSlack is how far past interval_hours the next funding time
	// may be before the two are considered inconsistent.
	fundingIntervalSlack = 5 * time.Minute

	// maxExamples caps the symbols named as examples in the evidence.
	maxExamples = 5

	// flagBoundarySlack stops the API's stale/usable flags and our own age
	// calculation from "disagreeing" merely because they sampled the clock a
	// few milliseconds apart right at the threshold.
	flagBoundarySlack = time.Second
)

// DefaultSymbols are the instruments every run must observe, on a venue whose
// contracts are in USDT.
var DefaultSymbols = []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}

// SymbolsOf are the instruments a run of exchange must observe: its BTC and ETH
// perpetuals, in the asset it settles them in.
func SymbolsOf(exchange string) []string {
	return []string{ccxtutil.PerpetualSymbol(exchange, "BTC"), ccxtutil.PerpetualSymbol(exchange, "ETH")}
}

// Pairable reports whether an exchange's contracts can pair with the other
// venues', which pair by symbol and are in USDT. A run of several venues is made
// of such venues only.
func Pairable(exchange string) bool {
	return ccxtutil.SettleAssetOf(exchange) == "USDT"
}

// Spec is what a run requires of the exchange's data.
type Spec struct {
	Exchange string
	// Symbols must each have a market, MinTickers valid ticker observations
	// and a known funding rate.
	Symbols []string
	// Window is how long the API is observed once it is up.
	Window       time.Duration
	PollInterval time.Duration
	// MinTickers is the number of distinct (by exchange timestamp) valid
	// ticker observations required per symbol within Window.
	MinTickers    int
	MaxTickerAge  time.Duration
	MaxFundingAge time.Duration
	MaxFutureSkew time.Duration
}

// DefaultSpec returns the requirements for exchange with the product's
// default quote-quality thresholds.
func DefaultSpec(exchange string) Spec {
	p := domain.DefaultQualityPolicy()
	return Spec{
		Exchange:      exchange,
		Symbols:       SymbolsOf(exchange),
		Window:        60 * time.Second,
		PollInterval:  DefaultPollInterval,
		MinTickers:    DefaultMinTickers,
		MaxTickerAge:  p.MaxTickerAge,
		MaxFundingAge: p.MaxFundingAge,
		MaxFutureSkew: p.MaxFutureSkew,
	}
}

// Policy is the quality policy the API under test must be started with so
// that its flags use the same thresholds as this spec.
func (s Spec) Policy() domain.QualityPolicy {
	return domain.QualityPolicy{
		MaxTickerAge:  s.MaxTickerAge,
		MaxFundingAge: s.MaxFundingAge,
		MaxFutureSkew: s.MaxFutureSkew,
	}
}

// Validate rejects a spec that cannot produce a meaningful verdict.
func (s Spec) Validate() error {
	switch {
	case s.Exchange == "":
		return fmt.Errorf("spec: exchange is required")
	case len(s.Symbols) == 0:
		return fmt.Errorf("spec: at least one required symbol is needed")
	case s.Window <= 0:
		return fmt.Errorf("spec: window must be positive, got %s", s.Window)
	case s.PollInterval <= 0:
		return fmt.Errorf("spec: poll interval must be positive, got %s", s.PollInterval)
	case s.MinTickers < 1:
		return fmt.Errorf("spec: min tickers must be at least 1, got %d", s.MinTickers)
	case s.MaxTickerAge <= 0 || s.MaxFundingAge <= 0:
		return fmt.Errorf("spec: max ticker/funding age must be positive, got %s/%s", s.MaxTickerAge, s.MaxFundingAge)
	case s.MaxFutureSkew < 0:
		return fmt.Errorf("spec: max future skew must not be negative, got %s", s.MaxFutureSkew)
	}
	for _, sym := range s.Symbols {
		if _, _, _, ok := splitPerpSymbol(sym); !ok {
			return fmt.Errorf("spec: symbol %q is not a BASE/QUOTE:SETTLE perpetual", sym)
		}
	}
	return nil
}

// splitPerpSymbol splits a CCXT linear perpetual symbol "BASE/QUOTE:SETTLE".
func splitPerpSymbol(symbol string) (base, quote, settle string, ok bool) {
	pair, settle, found := strings.Cut(symbol, ":")
	if !found || settle == "" {
		return "", "", "", false
	}
	base, quote, found = strings.Cut(pair, "/")
	if !found || base == "" || quote == "" {
		return "", "", "", false
	}
	return base, quote, settle, true
}
