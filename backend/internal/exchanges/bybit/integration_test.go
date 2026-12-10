//go:build integration

// Package bybit integration tests call Bybit's real public REST/WebSocket
// endpoints. They require non-US network egress (Bybit geo-blocks US IPs;
// see issue #4) and are gated behind the "integration" build tag so `go
// test ./...` never dials the network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/bybit/...
//
// The raw responses are recorded under testdata/fixtures/ for the replay e2e
// (issue #7) only when the whole run passes and observed every file; a failing
// run, or one narrowed with -run, records nothing.
package bybit

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
)

const (
	integrationWindow           = 30 * time.Second
	integrationMinTickerUpdates = 3
)

var (
	integrationSymbols = []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}
	// integrationNativeIDs is Bybit's own instrument id for each symbol
	// above (see issue #5: "native id matches").
	integrationNativeIDs = map[string]string{
		"BTC/USDT:USDT": "BTCUSDT",
		"ETH/USDT:USDT": "ETHUSDT",
	}
)

// recording is this venue's replay fixtures: the raw responses for
// integrationSymbols. TestMain writes it only if the whole run passes and
// observed every file.
var recording = venuetest.NewRecorder("markets.json", "tickers.json", "funding_rates.json")

func TestMain(m *testing.M) { os.Exit(venuetest.RunAndRecord(m, recording)) }

func newIntegrationClient(t *testing.T) *Client {
	t.Helper()
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { c.api.Close() })
	return c
}

// TestIntegrationFetchMarkets asserts FetchMarkets -> domain.Market mapping
// for BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual, positive
// contract size, fees present, and native id matching Bybit's own symbol.
func TestIntegrationFetchMarkets(t *testing.T) {
	c := newIntegrationClient(t)

	raw, err := c.api.FetchMarkets()
	if err != nil {
		t.Fatalf("FetchMarkets: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("FetchMarkets returned no markets")
	}

	bySymbol := make(map[string]ccxt.MarketInterface, len(raw))
	for _, m := range raw {
		if m.Symbol != nil {
			bySymbol[*m.Symbol] = m
		}
	}

	fixture := make(map[string]ccxt.MarketInterface, len(integrationSymbols))
	now := time.Now().UTC()
	for _, symbol := range integrationSymbols {
		rawMarket, ok := bySymbol[symbol]
		if !ok {
			t.Errorf("market %s: not present in FetchMarkets response (count=%d)", symbol, len(raw))
			continue
		}
		fixture[symbol] = rawMarket

		mapped := mapMarket(rawMarket, now)
		if err := validateMarket(rawMarket, mapped); err != nil {
			t.Errorf("market %s: %v", symbol, err)
			continue
		}

		wantNativeID := integrationNativeIDs[symbol]
		if rawMarket.Id == nil || *rawMarket.Id != wantNativeID {
			t.Errorf("market %s: native id = %q, want %q", symbol, ccxtutil.DerefString(rawMarket.Id), wantNativeID)
		}
	}

	// A venue category Gembo does not map would drop its contracts from every
	// opportunity without a sign: fail here, where it can be mapped (issue #29).
	venuetest.CheckAssetClasses(t, exchangeID, raw)
	venuetest.CheckTradingStatuses(t, exchangeID, raw)

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates ->
// domain.FundingRate mapping for BTC/USDT:USDT and ETH/USDT:USDT: known
// interval (Bybit currently reports 8h for both), next funding time in the
// future, and a rate within a sanity bound. It makes the call the way the
// adapter does, for every contract: no interval a row reports may be lost, and
// the rows left unknown are logged.
func TestIntegrationFetchFundingRates(t *testing.T) {
	c := newIntegrationClient(t)

	rates, err := c.api.FetchFundingRates()
	if err != nil {
		t.Fatalf("FetchFundingRates: %v", err)
	}

	now := time.Now().UTC()
	bySymbol := make(map[string]ccxt.FundingRate, len(rates.FundingRates))
	mappedAll := make([]domain.FundingRate, 0, len(rates.FundingRates))
	for _, fr := range rates.FundingRates {
		if fr.Symbol != nil {
			bySymbol[*fr.Symbol] = fr
			mappedAll = append(mappedAll, mapFundingRate(fr, now))
		}
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("FetchFundingRates: %d rows, interval known=%d unknown=%d %v", len(mappedAll), known, unknown, unknownSymbols)
	dropped := venuetest.DroppedIntervals(bySymbol,
		func(raw ccxt.FundingRate) string { return venuetest.InfoValue(raw, "fundingIntervalHour") },
		func(raw ccxt.FundingRate) domain.FundingRate { return mapFundingRate(raw, now) })
	if len(dropped) > 0 {
		t.Errorf("%d rows report fundingIntervalHour but map to an unknown interval: %v", len(dropped), dropped)
	}

	fixture := make(map[string]ccxt.FundingRate, len(integrationSymbols))
	for _, symbol := range integrationSymbols {
		rawRate, ok := bySymbol[symbol]
		if !ok {
			t.Errorf("funding rate %s: not present in FetchFundingRates response", symbol)
			continue
		}
		// The recording holds the interval the adapter uses, because replay
		// maps rows with the venue-neutral mapper.
		rawRate = withReportedInterval(rawRate)
		fixture[symbol] = rawRate

		mapped := mapFundingRate(rawRate, now)
		if err := validateFundingRate(rawRate, mapped, now); err != nil {
			t.Errorf("funding rate %s: %v", symbol, err)
		}
	}

	recording.Add(t, "funding_rates.json", fixture)
}

// TestIntegrationWatchTickers asserts WatchTickers -> domain.Ticker mapping:
// within a bounded window, at least integrationMinTickerUpdates valid
// updates per symbol with a positive, uncrossed quote and an exchange
// timestamp.
func TestIntegrationWatchTickers(t *testing.T) {
	c := newIntegrationClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	obs := venuetest.Observe(ctx, integrationSymbols, integrationMinTickerUpdates,
		func() (ccxt.Tickers, error) {
			return c.api.WatchTickers(ccxt.WithWatchTickersSymbols(integrationSymbols))
		},
		func(raw ccxt.Ticker) (string, error) {
			mapped := mapTicker(raw, time.Now().UTC())
			return mapped.Symbol, validateTicker(raw, mapped)
		})

	for _, err := range obs.Invalid {
		t.Errorf("ticker update: %v", err)
	}
	for _, msg := range obs.Shortfalls("ticker", integrationSymbols, integrationMinTickerUpdates, integrationWindow) {
		t.Error(msg)
	}
	for _, raw := range obs.First {
		if err := venuetest.CheckChange24h(exchangeID, raw, mapTicker(raw, time.Now().UTC())); err != nil {
			t.Error(err)
		}
	}

	recording.Add(t, "tickers.json", obs.First)
}

// TestIntegrationTickers asserts the adapter's own subscription against the
// real venue: markets loaded once, a session instance sharing them, and a
// complete quote for each symbol, never losing one once it has it.
func TestIntegrationTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	ch, err := c.Tickers(ctx, integrationSymbols)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	obs := venuetest.ObserveMerged(ctx, ch, integrationSymbols, integrationMinTickerUpdates)

	for _, err := range obs.Unquoted {
		t.Errorf("ticker published without a quote: %v", err)
	}
	for _, err := range obs.Regressions {
		t.Errorf("ticker lost a quote it had: %v", err)
	}
	for _, msg := range obs.Shortfalls(integrationSymbols, integrationMinTickerUpdates, integrationWindow) {
		t.Error(msg)
	}
}

// TestIntegrationFetchOrderBook asserts the order book call the private e2e sizes
// its markets by (issue #74): both sides hold levels, best price first, and the
// best bid is below the best ask.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)

	for _, symbol := range integrationSymbols {
		// As many levels as the private e2e asks for.
		ob, err := c.FetchOrderBook(context.Background(), symbol, 200)
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		if err := ob.Validate(); err != nil {
			t.Errorf("order book %s: %v", symbol, err)
		}
		if ob.Symbol != symbol {
			t.Errorf("order book symbol = %q, want %q", ob.Symbol, symbol)
		}
		// A liquid market has more than the top of the book to sum depth over.
		if len(ob.Bids) < 5 || len(ob.Asks) < 5 {
			t.Errorf("order book %s has %d bids and %d asks, want at least 5 of each", symbol, len(ob.Bids), len(ob.Asks))
		}
	}
}
