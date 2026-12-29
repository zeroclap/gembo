//go:build integration

// Package hyperliquid integration tests call Hyperliquid's real public REST and
// WebSocket endpoints (issue #246). They need network egress that reaches
// api.hyperliquid.xyz, and are gated behind the "integration" build tag so
// `go test ./...` never dials the network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/hyperliquid/...
//
// There is one test per call the adapter makes (FetchMarkets, the metaAndAssetCtxs price
// list, FetchFundingRates with predictedFundings, FetchOrderBook,
// FetchFundingRateHistory), each asserting the raw response and its mapping to
// the domain model; one on the adapter's own connection to the bbo stream, which
// CCXT is not used for; and two on the merged Tickers stream. The raw responses
// are recorded under testdata/fixtures/ for the replay e2e only when the whole
// run passes and observed every file; a failing run, or one narrowed with -run,
// records nothing.
//
// The adapter takes and gives Gembo's symbols, CCXT's calls take CCXT's
// (ccxtutil.SharedSymbol). A recording holds CCXT's throughout, so what the
// adapter itself builds is recorded under CCXT's name too.
package hyperliquid

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
)

const (
	integrationWindow     = 30 * time.Second
	integrationMinUpdates = 3
	// everyContractWindow is how long the load of every contract is read.
	everyContractWindow = 60 * time.Second
	// settlementGap is the longest a BTC or ETH perpetual goes without a
	// settlement here: an hour and the time to publish one.
	settlementGap = time.Hour + 5*time.Minute
)

// symbols are Gembo's names of the venue's BTC and ETH perpetuals, which are
// priced in USDT and settle in USDC.
var symbols = []string{
	ccxtutil.PerpetualSymbol(exchangeID, "BTC"),
	ccxtutil.PerpetualSymbol(exchangeID, "ETH"),
}

// nativeIDs is the venue's name of each, which its requests take.
var nativeIDs = map[string]string{symbols[0]: "BTC", symbols[1]: "ETH"}

// recording is this venue's replay fixtures. TestMain writes it only if the
// whole run passes and observed every file.
var recording = venuetest.NewRecorder("markets.json", "tickers.json", "bids_asks.json", "funding_rates.json", "funding_history.json", "order_book.json")

var runStarted = time.Now().UTC()

// venueSymbol is CCXT's name of the contract Gembo calls symbol.
func venueSymbol(t *testing.T, symbol string) string {
	t.Helper()
	venue, ok := ccxtutil.VenueSymbol(exchangeID, symbol)
	if !ok {
		t.Fatalf("%s: the venue can have no contract of that name", symbol)
	}
	return venue
}

// recorded is the adapter's own tickers as a recording holds them: under
// CCXT's names.
func recorded(t *testing.T, tickers map[string]ccxt.Ticker) map[string]ccxt.Ticker {
	t.Helper()
	out := make(map[string]ccxt.Ticker, len(tickers))
	for symbol, tk := range tickers {
		venue := venueSymbol(t, symbol)
		tk.Symbol = &venue
		out[venue] = tk
	}
	return out
}

func TestMain(m *testing.M) { os.Exit(venuetest.RunAndRecord(m, recording)) }

func newIntegrationClient(t *testing.T) *Client {
	t.Helper()
	return New(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// loadedIntegrationClient has read its markets, as Tickers and FundingRates do.
func loadedIntegrationClient(t *testing.T) *Client {
	t.Helper()
	c := newIntegrationClient(t)
	if err := c.markets.Load(c.loadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
	return c
}

// TestIntegrationFetchMarkets asserts FetchMarkets -> domain.Market for BTC and
// ETH: present, linear perpetual settled in USDC, fees present, trading and
// crypto, a contract size of 1 and the venue's name as native id. It checks the
// asset class and trading status of every perpetual, and that the list holds no
// builder-deployed contract.
func TestIntegrationFetchMarkets(t *testing.T) {
	c := newIntegrationClient(t)

	raw, err := c.api.FetchMarkets()
	if err != nil {
		t.Fatalf("FetchMarkets: %v", err)
	}
	bySymbol := make(map[string]ccxt.MarketInterface, len(raw))
	delisted := 0
	for _, m := range raw {
		if ccxtutil.DerefString(m.Type) != swapType {
			t.Errorf("FetchMarkets lists %s of type %s, want perpetuals only", ccxtutil.DerefString(m.Symbol), ccxtutil.DerefString(m.Type))
		}
		if m.Active != nil && !*m.Active {
			delisted++
		}
		bySymbol[ccxtutil.DerefString(m.Symbol)] = m
	}
	t.Logf("FetchMarkets: %d perpetuals, %d of them delisted", len(raw), delisted)
	if len(raw) < 100 {
		t.Errorf("FetchMarkets returned %d perpetuals, want the main dex's", len(raw))
	}

	fixture := make(map[string]ccxt.MarketInterface, len(symbols))
	now := time.Now().UTC()
	for _, symbol := range symbols {
		venue := venueSymbol(t, symbol)
		rawMarket, ok := bySymbol[venue]
		if !ok {
			t.Errorf("market %s: not present in FetchMarkets response (count=%d)", venue, len(raw))
			continue
		}
		fixture[venue] = rawMarket

		mapped := mapMarket(rawMarket, now)
		if err := venuetest.ValidateMarket(rawMarket, mapped); err != nil {
			t.Errorf("market %s: %v", symbol, err)
			continue
		}
		if mapped.Symbol != symbol || mapped.NativeID != nativeIDs[symbol] || mapped.QuoteAsset != "USDT" || mapped.SettleAsset != "USDC" {
			t.Errorf("market %s: %s native id %q quote %q settle %q, want %s, %q, USDT and USDC", venue, mapped.Symbol, mapped.NativeID, mapped.QuoteAsset, mapped.SettleAsset, symbol, nativeIDs[symbol])
		}
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s min_amount=%s min_cost=%s taker=%s maker=%s info=%v",
			symbol, mapped.NativeID, mapped.ContractSize, mapped.AmountStep, mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee, rawMarket.Info)
	}

	venuetest.CheckAssetClasses(t, exchangeID, raw)
	venuetest.CheckTradingStatuses(t, exchangeID, raw)

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates with
// predictedFundings -> domain.FundingRate: a known interval, a next funding time
// in the future and a rate within a sanity bound for BTC and ETH, and an
// interval for every contract that is listed.
func TestIntegrationFetchFundingRates(t *testing.T) {
	c := loadedIntegrationClient(t)

	rates, err := c.api.FetchFundingRates()
	if err != nil {
		t.Fatalf("FetchFundingRates: %v", err)
	}
	schedules, err := c.fetchFundingSchedules()
	if err != nil {
		t.Fatalf("predictedFundings: %v", err)
	}
	if len(schedules) == 0 {
		t.Fatalf("predictedFundings has no %s entry", predictedVenue)
	}

	now := time.Now().UTC()
	bySymbol := make(map[string]ccxt.FundingRate, len(rates.FundingRates))
	var mapped []domain.FundingRate
	for _, fr := range rates.FundingRates {
		_, coin, listed := c.coins.listed(ccxtutil.DerefString(fr.Symbol))
		if !listed {
			continue
		}
		fr = withSchedule(fr, schedules[coin], now)
		bySymbol[*fr.Symbol] = fr
		mapped = append(mapped, mapFundingRate(fr, now))
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mapped)
	intervals := map[int]int{}
	for _, fr := range mapped {
		intervals[fr.IntervalHours]++
	}
	t.Logf("funding rates: %d listed, interval known=%d unknown=%d %v; hours: %v", len(mapped), known, unknown, unknownSymbols, intervals)
	if unknown > 0 {
		t.Errorf("%d listed contracts have no funding interval: %v", unknown, unknownSymbols)
	}

	fixture := make(map[string]ccxt.FundingRate, len(symbols))
	for _, symbol := range symbols {
		venue := venueSymbol(t, symbol)
		rawRate, ok := bySymbol[venue]
		if !ok {
			t.Errorf("funding rate %s: not present", venue)
			continue
		}
		if got, _, _ := c.coins.listed(venue); got != symbol {
			t.Errorf("funding rate %s: emitted as %q, want %s", venue, got, symbol)
		}
		fixture[venue] = rawRate
		m := mapFundingRate(rawRate, now)
		if err := venuetest.ValidateFundingRate(rawRate, m, now); err != nil {
			t.Errorf("funding rate %s: %v", symbol, err)
		}
		t.Logf("funding rate %s: %s every %d h, next %s", symbol, m.Rate, m.IntervalHours, m.NextFundingTime)
	}

	recording.Add(t, "funding_rates.json", fixture)
}

// TestIntegrationFetchPrices asserts the price list the adapter polls: a last
// price and volume for every listed contract and no bid or ask.
func TestIntegrationFetchPrices(t *testing.T) {
	c := loadedIntegrationClient(t)

	all, err := c.fetchPrices()
	if err != nil {
		t.Fatalf("metaAndAssetCtxs: %v", err)
	}
	t.Logf("prices: %d contracts", len(all))
	if len(all) < 100 {
		t.Errorf("%d prices, want every listed contract's", len(all))
	}
	bySymbol := make(map[string]ccxt.Ticker, len(all))
	for _, raw := range all {
		bySymbol[ccxtutil.DerefString(raw.Symbol)] = raw
	}

	fixture := make(map[string]ccxt.Ticker, len(symbols))
	now := time.Now().UTC()
	for _, symbol := range symbols {
		raw, ok := bySymbol[symbol]
		if !ok {
			t.Errorf("price %s: not present", symbol)
			continue
		}
		fixture[symbol] = raw
		mapped := mapTicker(raw, now)
		if err := venuetest.ValidatePrice(raw, mapped); err != nil {
			t.Error(err)
		}
		if !mapped.Volume24h.IsPositive() {
			t.Errorf("price %s: volume_24h is %s, want positive", symbol, mapped.Volume24h)
		}
		if mapped.Change24h.Valid {
			t.Errorf("price %s: change_24h %s, but it is not verified for this venue", symbol, mapped.Change24h.Decimal)
		}
		t.Logf("price %s: %s, volume %s, context %v", symbol, mapped.Price, mapped.Volume24h, raw.Info)
	}

	recording.Add(t, "tickers.json", recorded(t, fixture))
}

// bookWatch connects the adapter's own book connection to the real stream and
// returns it as the kind of watch call venuetest.Observe drives.
func bookWatch(t *testing.T, c *Client, want []string) func() (ccxt.Tickers, error) {
	t.Helper()
	coins := make(map[string]string, len(want))
	for _, symbol := range want {
		coin, ok := c.coins.coinOf(symbol)
		if !ok {
			t.Fatalf("%s is not listed", symbol)
		}
		coins[symbol] = coin
	}
	conn := newBookConn(slog.New(slog.NewTextHandler(io.Discard, nil)), bookStreamURL, coins)
	conn.keepRaw = true
	conn.start()
	t.Cleanup(conn.close)
	return func() (ccxt.Tickers, error) {
		updates, err := conn.next()
		if err != nil {
			return ccxt.Tickers{}, err
		}
		books := make(map[string]ccxt.Ticker, len(updates))
		for _, u := range updates {
			books[ccxtutil.DerefString(u.book.Symbol)] = u.book
		}
		return ccxt.Tickers{Tickers: books}, nil
	}
}

// TestIntegrationBookStream asserts the adapter's connection to the bbo stream:
// every update carries the venue's time, a positive uncrossed bid and ask and
// sizes that are the venue's own, which are base units.
func TestIntegrationBookStream(t *testing.T) {
	c := loadedIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	obs := venuetest.Observe(ctx, symbols, integrationMinUpdates, bookWatch(t, c, symbols),
		func(raw ccxt.Ticker) (string, error) {
			size := c.markets.ContractSize(venueSymbol(t, ccxtutil.DerefString(raw.Symbol)))
			mapped := mapBidAsk(raw, time.Now().UTC(), size)
			if err := venuetest.CheckTopOfBookSizes(exchangeID, raw, mapped, size); err != nil {
				return mapped.Symbol, err
			}
			return mapped.Symbol, venuetest.ValidateBidAsk(raw, mapped)
		})

	for _, err := range obs.Invalid {
		t.Errorf("bbo update: %v", err)
	}
	if obs.LastErr != nil {
		t.Logf("last stream error: %v", obs.LastErr)
	}
	for _, msg := range obs.Shortfalls("bbo stream", symbols, integrationMinUpdates, integrationWindow) {
		t.Error(msg)
	}
	for symbol, raw := range obs.First {
		t.Logf("bbo %s: %v", symbol, raw.Info)
	}

	recording.Add(t, "bids_asks.json", recorded(t, obs.First))
}

// TestIntegrationTickers asserts what the adapter emits after merging the two
// sources, and that the venue's channel can deliver changes within a second.
func TestIntegrationTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	ch, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	stream := venuetest.ReadStream(ctx, ch)
	obs := venuetest.ObserveMerged(context.Background(), venuetest.Replay(stream), symbols, integrationMinUpdates)

	for _, q := range obs.Quotes {
		if err := venuetest.CheckTopOfBookValue(q); err != nil {
			t.Errorf("adapter ticker: %v", err)
			break
		}
	}
	for _, err := range obs.Unquoted {
		t.Errorf("merged ticker published without a quote: %v", err)
	}
	for _, err := range obs.Regressions {
		t.Errorf("merged ticker lost a quote it had: %v", err)
	}
	for _, msg := range obs.Shortfalls(symbols, integrationMinUpdates, integrationWindow) {
		t.Error(msg)
	}
	t.Logf("quote cadence %s", venuetest.MeasureQuoteCadence(stream, symbols[0]))
	if err := venuetest.CheckQuoteCadence(exchangeID, symbols[0], stream); err != nil {
		t.Error(err)
	}
}

// TestIntegrationTickersEveryContract reads the adapter as the collector uses
// it: every listed contract at once, on the one connection. It is what shows a
// limit on subscriptions or messages: a refused subscription, a closed
// connection or contracts that never get a book.
func TestIntegrationTickersEveryContract(t *testing.T) {
	c := newIntegrationClient(t)
	setup, cancelSetup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSetup()
	markets, err := c.Markets(setup)
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	var all []string
	for _, m := range markets {
		if m.TradingStatus == domain.TradingStatusTrading {
			all = append(all, m.Symbol)
		}
	}
	if len(all) < 100 {
		t.Fatalf("%d perpetuals trade, want at least 100", len(all))
	}

	ctx, cancel := context.WithTimeout(context.Background(), everyContractWindow)
	defer cancel()
	ch, err := c.Tickers(ctx, all)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	stream := venuetest.ReadStream(ctx, ch)

	obs := venuetest.ObserveMerged(context.Background(), venuetest.Replay(stream), symbols, integrationMinUpdates)
	for _, err := range obs.Unquoted {
		t.Errorf("merged ticker published without a quote: %v", err)
	}
	for _, err := range obs.Regressions {
		t.Errorf("merged ticker lost a quote it had: %v", err)
	}
	for _, msg := range obs.Shortfalls(symbols, integrationMinUpdates, everyContractWindow) {
		t.Error(msg)
	}
	for _, symbol := range symbols {
		t.Logf("quote cadence %s", venuetest.MeasureQuoteCadence(stream, symbol))
		if err := venuetest.CheckQuoteCadence(exchangeID, symbol, stream); err != nil {
			t.Error(err)
		}
	}

	booked := map[string]bool{}
	for _, tk := range stream {
		if tk.Bid.IsPositive() && tk.Ask.IsPositive() {
			booked[tk.Symbol] = true
		}
	}
	var silent []string
	for _, symbol := range all {
		if !booked[symbol] {
			silent = append(silent, symbol)
		}
	}
	t.Logf("%d of %d contracts had a book in %s; %d had none: %v", len(booked), len(all), everyContractWindow, len(silent), silent)
	if len(silent) > len(all)/10 {
		t.Errorf("%d of %d contracts had no book in %s, want at most a tenth: %v", len(silent), len(all), everyContractWindow, silent)
	}
}

// TestIntegrationFetchOrderBook asserts the order book call depth at size is
// worked out from: both sides hold levels, best first, not crossed, with the
// venue's time. The venue returns at most 20 a side, in base units.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)

	fixture := make(map[string]ccxt.OrderBook, len(symbols))
	for _, symbol := range symbols {
		venue := venueSymbol(t, symbol)
		api, err := c.depthAPI.For(venue)
		if err != nil {
			t.Fatalf("markets: %v", err)
		}
		raw, err := api.FetchOrderBook(venue)
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		if err := venuetest.ValidateOrderBook(base.MapOrderBook(raw, symbol, now), symbol, now); err != nil {
			t.Error(err)
		}
		fixture[venue] = raw
		t.Logf("order book %s: %d bids, %d asks, best %v / %v", symbol, len(raw.Bids), len(raw.Asks), raw.Bids[:min(1, len(raw.Bids))], raw.Asks[:min(1, len(raw.Asks))])

		for _, levels := range []int{5, 20, venuetest.BookLevels} {
			ob, err := c.FetchOrderBook(context.Background(), symbol, levels)
			if err != nil {
				t.Fatalf("FetchOrderBook %s at %d levels: %v", symbol, levels, err)
			}
			if err := venuetest.ValidateOrderBook(ob, symbol, time.Now().UTC()); err != nil {
				t.Errorf("at %d levels: %v", levels, err)
			}
			if len(ob.Bids) > levels || len(ob.Asks) > levels {
				t.Errorf("order book %s has %d bids and %d asks, want at most %d", symbol, len(ob.Bids), len(ob.Asks), levels)
			}
		}
	}

	recording.Add(t, "order_book.json", fixture)
}

// hourly fails t for a settlement more than an hour after the one before it.
// venuetest.ValidateFundingHistory allows the 8 h of other venues.
func hourly(t *testing.T, what string, rows []domain.FundingSettlement) {
	t.Helper()
	for i := 1; i < len(rows); i++ {
		if gap := rows[i].SettledAt.Sub(rows[i-1].SettledAt); gap > settlementGap {
			t.Errorf("%s: %s between %s and %s, want hourly settlements", what, gap, rows[i-1].SettledAt, rows[i].SettledAt)
			return
		}
	}
}

// TestIntegrationFundingSettlements asserts the history: hourly settlements with
// the paid rate, and a window of more than one of the venue's pages read whole.
func TestIntegrationFundingSettlements(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Eight days: replaying the recording serves a week of it.
	since := runStarted.Add(-8 * 24 * time.Hour)
	w, err := ccxtutil.NewHistoryWindow(since, runStarted)
	if err != nil {
		t.Fatal(err)
	}
	fixture := make(map[string][]ccxt.FundingRateHistory, len(symbols))
	for _, symbol := range symbols {
		whole, err := c.FundingSettlements(ctx, symbol, since, runStarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := venuetest.ValidateFundingHistory(whole, exchangeID, symbol, since, runStarted); err != nil {
			t.Fatal(err)
		}
		hourly(t, symbol+" over 8 days", whole)

		// 30 days of hourly settlements are 720 rows: two of the venue's pages.
		long := runStarted.Add(-30 * 24 * time.Hour)
		rows, err := c.FundingSettlements(ctx, symbol, long, runStarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := venuetest.ValidateFundingHistory(rows, exchangeID, symbol, long, runStarted); err != nil {
			t.Errorf("over 30 days: %v", err)
		}
		hourly(t, symbol+" over 30 days", rows)
		if len(rows) <= historyPageMax {
			t.Errorf("over 30 days: %d settlements, want more than one page of %d", len(rows), historyPageMax)
		}

		// The second after a settlement has none.
		after := whole[len(whole)-1].SettledAt.Add(time.Second)
		none, err := c.FundingSettlements(ctx, symbol, after, after.Add(time.Second))
		if err != nil || none == nil || len(none) != 0 {
			t.Errorf("funding history %s of an empty window: %#v, %v, want an empty slice", symbol, none, err)
		}

		venue := venueSymbol(t, symbol)
		raw, err := c.historyRows(ctx, venue, w)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 0 {
			t.Logf("funding history %s: %d rows, first %v", symbol, len(raw), raw[0].Info)
		}
		fixture[venue] = raw
	}

	if _, err := c.FundingSettlements(ctx, "NOSUCH/USDT:USDT", since, runStarted); err == nil {
		t.Error("funding history of an unknown symbol: no error")
	}

	recording.Add(t, "funding_history.json", fixture)
}
