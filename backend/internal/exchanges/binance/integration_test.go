//go:build integration

// Package binance integration tests call Binance's real public REST/WebSocket
// endpoints (issue #27). They require non-US network egress (Binance geo-blocks
// US IPs with HTTP 451; see issue #4) that reaches fapi.binance.com and
// fstream.binance.com directly, including WebSocket upgrades, and are gated
// behind the "integration" build tag so `go test ./...` never dials the
// network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/binance/...
//
// There is one test per CCXT call the adapter makes (FetchMarkets,
// FetchFundingRates, FetchFundingIntervals, FetchOrderBook, WatchTickers), each
// asserting the raw CCXT response and its mapping to the domain model, one on the
// per-symbol book stream the adapter reads without CCXT (issue #267), plus one on
// the funding rows as the adapter emits them, one on its merged Tickers stream
// and one on that stream over every contract at once. The raw responses are
// recorded under testdata/fixtures/ for the replay e2e
// (issue #7) only when the whole run passes and observed every file; a failing
// run, or one narrowed with -run, records nothing.
package binance

import (
	"context"
	"io"
	"log/slog"
	"os"
	"reflect"
	"sort"
	"strings"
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
)

// integrationNativeIDs is Binance's own instrument id for each symbol.
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "BTCUSDT",
	"ETH/USDT:USDT": "ETHUSDT",
}

// recording is this venue's replay fixtures. TestMain writes it only if the
// whole run passes and observed every file.
var recording = venuetest.NewRecorder("markets.json", "tickers.json", "bids_asks.json", "funding_rates.json", "funding_history.json", "order_book.json")

func TestMain(m *testing.M) { os.Exit(venuetest.RunAndRecord(m, recording)) }

func newIntegrationClient(t *testing.T) *Client {
	t.Helper()
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { c.api.Close() })
	return c
}

// TestIntegrationFetchMarkets asserts FetchMarkets -> domain.Market for
// BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual, positive
// contract size, fees present, and native id matching Binance's own symbol.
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

	fixture := make(map[string]ccxt.MarketInterface, len(venuetest.Symbols))
	now := time.Now().UTC()
	for _, symbol := range venuetest.Symbols {
		rawMarket, ok := bySymbol[symbol]
		if !ok {
			t.Errorf("market %s: not present in FetchMarkets response (count=%d)", symbol, len(raw))
			continue
		}
		fixture[symbol] = rawMarket

		mapped := mapMarket(rawMarket, now)
		if err := venuetest.ValidateMarket(rawMarket, mapped); err != nil {
			t.Errorf("market %s: %v", symbol, err)
			continue
		}
		if want := integrationNativeIDs[symbol]; rawMarket.Id == nil || *rawMarket.Id != want {
			t.Errorf("market %s: native id = %q, want %q", symbol, ccxtutil.DerefString(rawMarket.Id), want)
		}
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s min_amount=%s min_cost=%s taker=%s maker=%s",
			symbol, ccxtutil.DerefString(rawMarket.Id), mapped.ContractSize, mapped.AmountStep, mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee)
	}
	t.Logf("FetchMarkets: %d markets", len(raw))

	// A venue category Gembo does not map would drop its contracts from every
	// opportunity without a sign: fail here, where it can be mapped (issue #29).
	venuetest.CheckAssetClasses(t, exchangeID, raw)
	venuetest.CheckTradingStatuses(t, exchangeID, raw)

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates ->
// domain.FundingRate for BTC/USDT:USDT and ETH/USDT:USDT on everything except
// the interval: Binance's premium index does not report one, and
// TestIntegrationFetchFundingIntervals and TestIntegrationFundingRates cover
// where it comes from. Rate within a sanity bound, next funding time in the
// future.
func TestIntegrationFetchFundingRates(t *testing.T) {
	c := newIntegrationClient(t)

	rates, err := c.api.FetchFundingRates()
	if err != nil {
		t.Fatalf("FetchFundingRates: %v", err)
	}
	if len(rates.FundingRates) == 0 {
		t.Fatal("FetchFundingRates returned no funding rates")
	}

	now := time.Now().UTC()
	withInterval := 0
	for _, fr := range rates.FundingRates {
		if fr.Interval != nil && *fr.Interval != "" {
			withInterval++
		}
	}
	t.Logf("FetchFundingRates: %d rows, %d report an interval themselves", len(rates.FundingRates), withInterval)

	for _, symbol := range venuetest.Symbols {
		rawRate, ok := rates.FundingRates[symbol]
		if !ok {
			t.Errorf("funding rate %s: not present in FetchFundingRates response", symbol)
			continue
		}
		mapped := mapFundingRate(rawRate, now)
		if err := venuetest.ValidateFundingRateValue(mapped, now); err != nil {
			t.Errorf("funding rate %s: %v", symbol, err)
		}
	}
}

// TestIntegrationFetchFundingIntervals asserts FetchFundingIntervals: Binance's
// fundingInfo, the only place the adapter can get an interval from. Every
// interval it reports must parse to a known number of hours, so that no real
// value is silently stored as unknown (issue #30's hypothesis). Whether BTC and
// ETH are listed at all is reported, not assumed: fundingInfo is documented to
// list symbols with adjusted funding parameters.
func TestIntegrationFetchFundingIntervals(t *testing.T) {
	c := newIntegrationClient(t)

	intervals, err := c.api.FetchFundingIntervals()
	if err != nil {
		t.Fatalf("FetchFundingIntervals: %v", err)
	}
	if len(intervals.FundingRates) == 0 {
		t.Fatal("FetchFundingIntervals returned no intervals")
	}

	var unparsed []string
	byHours := map[int]int{}
	for symbol, fr := range intervals.FundingRates {
		if hours := ccxtutil.IntervalFromString(fr.Interval); hours > 0 {
			byHours[hours]++
		} else {
			unparsed = append(unparsed, symbol+"="+ccxtutil.DerefString(fr.Interval))
		}
	}
	sort.Strings(unparsed)
	t.Logf("FetchFundingIntervals: %d symbols; by hours %v", len(intervals.FundingRates), byHours)
	if len(unparsed) > 0 {
		t.Errorf("%d intervals do not parse to a known number of hours (stored as unknown): %v", len(unparsed), unparsed)
	}
	for _, symbol := range venuetest.Symbols {
		fr, listed := intervals.FundingRates[symbol]
		t.Logf("fundingInfo lists %s: %v (interval %q)", symbol, listed, ccxtutil.DerefString(fr.Interval))
	}
}

// TestIntegrationFundingRates asserts the funding rows as the adapter emits
// them: FetchFundingRates with the interval filled in from
// FetchFundingIntervals, for BTC/USDT:USDT and ETH/USDT:USDT. This is the one
// that requires a known interval, and it is not loosened: if Binance does not
// report BTC's or ETH's interval, the failure is the evidence for issue #30,
// and no fixture is recorded. The unknown-interval count over all rows is
// reported either way.
func TestIntegrationFundingRates(t *testing.T) {
	c := newIntegrationClient(t)

	rates, err := c.api.FetchFundingRates()
	if err != nil {
		t.Fatalf("FetchFundingRates: %v", err)
	}
	intervals, err := c.api.FetchFundingIntervals()
	if err != nil {
		t.Fatalf("FetchFundingIntervals: %v", err)
	}

	now := time.Now().UTC()
	merged := make(map[string]ccxt.FundingRate, len(rates.FundingRates))
	mappedAll := make([]domain.FundingRate, 0, len(rates.FundingRates))
	for symbol, fr := range rates.FundingRates {
		fr = withReportedInterval(fr, intervals.FundingRates)
		merged[symbol] = fr
		mappedAll = append(mappedAll, mapFundingRate(fr, now))
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("funding rows after merge: %d, interval known=%d unknown=%d", len(mappedAll), known, unknown)
	t.Logf("unknown-interval symbols: %v", unknownSymbols)

	fixture := make(map[string]ccxt.FundingRate, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		rawRate, ok := merged[symbol]
		if !ok {
			t.Errorf("funding rate %s: not present in FetchFundingRates response", symbol)
			continue
		}
		fixture[symbol] = rawRate

		mapped := mapFundingRate(rawRate, now)
		if err := venuetest.ValidateFundingRate(rawRate, mapped, now); err != nil {
			t.Errorf("funding rate %s: %v", symbol, err)
		}
	}

	recording.Add(t, "funding_rates.json", fixture)
}

// TestIntegrationWatchTickers asserts the price stream: WatchTickers ->
// domain.Ticker over the whole market, as the adapter calls it
// (!miniTicker@arr). The stream has a last price and no top of book.
func TestIntegrationWatchTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	obs := venuetest.Observe(ctx, venuetest.Symbols, integrationMinUpdates,
		func() (ccxt.Tickers, error) { return c.api.WatchTickers() },
		func(raw ccxt.Ticker) (string, error) {
			mapped := mapTicker(raw, time.Now().UTC())
			return mapped.Symbol, venuetest.ValidatePrice(raw, mapped)
		})

	for _, err := range obs.Invalid {
		t.Errorf("ticker stream update: %v", err)
	}
	for _, msg := range obs.Shortfalls("ticker stream", venuetest.Symbols, integrationMinUpdates, integrationWindow) {
		t.Error(msg)
	}
	for symbol, raw := range obs.First {
		t.Logf("ticker stream %s: first valid update has timestamp=%v bid=%v ask=%v", symbol, raw.Timestamp != nil, raw.Bid != nil, raw.Ask != nil)
	}

	for _, raw := range obs.First {
		if err := venuetest.CheckChange24h(exchangeID, raw, mapTicker(raw, time.Now().UTC())); err != nil {
			t.Error(err)
		}
	}

	recording.Add(t, "tickers.json", obs.First)
}

// loadMarkets loads the markets as the adapter does before it watches: it reads
// the contract size of each from them.
func loadMarkets(t *testing.T, c *Client) {
	t.Helper()
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
}

// mapRawBook maps a raw book update as the adapter does.
func mapRawBook(c *Client, raw ccxt.Ticker) domain.Ticker {
	return mapBidAsk(raw, time.Now().UTC(), c.markets.ContractSize(ccxtutil.DerefString(raw.Symbol)))
}

// openIntegrationBooks opens one connection to the per-symbol book streams of
// symbols, as the adapter does, and returns what the adapter reads from it, in
// the shape of a CCXT watch.
func openIntegrationBooks(t *testing.T, c *Client, symbols []string) func() (ccxt.Tickers, error) {
	t.Helper()
	ids := make(map[string]string, len(symbols))
	for _, symbol := range symbols {
		id := c.markets.ID(symbol)
		if id == "" {
			t.Fatalf("market id of %s: none", symbol)
		}
		ids[symbol] = id
	}
	conn := newBookConn(c.logger, c.bookURL, ids)
	conn.keepRaw = true // the recording holds the frames as Binance sent them
	conn.start()
	t.Cleanup(conn.close)
	return func() (ccxt.Tickers, error) {
		books, err := conn.next()
		if err != nil {
			return ccxt.Tickers{}, err
		}
		out := ccxt.Tickers{Tickers: make(map[string]ccxt.Ticker, len(books))}
		for _, u := range books {
			out.Tickers[*u.book.Symbol] = u.book
		}
		return out, nil
	}
}

// integrationBookUpdates is how many distinct updates the book stream must give
// each symbol in the window. The aggregate !bookTicker sent a symbol once every
// 5 s, six in the window: BTC and ETH on a stream of their own give hundreds.
const integrationBookUpdates = 20

// TestIntegrationBookStream asserts the book stream: <symbol>@bookTicker on
// /public/ws -> domain.Ticker (bid/ask only), as the adapter reads it. Every
// update must carry an exchange timestamp and a positive, uncrossed bid/ask: the
// freshness of a Binance quote is this stream's. It is real time (issue #267): a
// stream that is throttled to a symbol every 5 s cannot give the number of
// updates that the aggregate could not.
func TestIntegrationBookStream(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()
	watch := openIntegrationBooks(t, c, venuetest.Symbols)

	obs := venuetest.Observe(ctx, venuetest.Symbols, integrationBookUpdates, watch,
		func(raw ccxt.Ticker) (string, error) {
			mapped := mapRawBook(c, raw)
			if err := venuetest.CheckTopOfBookSizes(exchangeID, raw, mapped, c.markets.ContractSize(mapped.Symbol)); err != nil {
				return mapped.Symbol, err
			}
			return mapped.Symbol, venuetest.ValidateBidAsk(raw, mapped)
		})

	for _, err := range obs.Invalid {
		t.Errorf("book stream update: %v", err)
	}
	for _, msg := range obs.Shortfalls("book stream", venuetest.Symbols, integrationBookUpdates, integrationWindow) {
		t.Error(msg)
	}

	// What the recording holds says what Binance sent, and the reader keeps it
	// as it came.
	for symbol, raw := range obs.First {
		info, ok := raw.Info.(map[string]any)
		if !ok || info["e"] != "bookTicker" || info["s"] != integrationNativeIDs[symbol] {
			t.Errorf("book stream %s: recorded frame = %#v, want the bookTicker frame of %s", symbol, raw.Info, integrationNativeIDs[symbol])
		}
	}
	recording.Add(t, "bids_asks.json", obs.First)
}

// everyContractWindow is how long the stream over every contract is read: the
// connections are dialled a stagger apart and each asks for its streams at four
// requests a second, which is a few seconds before the last of them delivers.
const everyContractWindow = 45 * time.Second

// TestIntegrationTickersEveryContract asserts what the single-symbol tests
// cannot: the book streams of every contract, spread over several connections as
// the collector subscribes them, deliver what one contract's do (issue #267). The
// contracts the venue trades are ranked by 24 h volume. BTC and ETH must move
// within a second (CheckQuoteCadence, with Binance not listed as slow) and keep
// their quotes, almost every one of the 200 most traded must have a book, and so
// must a quiet one. What it shows is a connection that carries too much: Binance
// closes it, or it falls behind, and its contracts go quiet.
//
// A contract's cadence is judged only for BTC and ETH, which always move: a quiet
// contract's book can stand still for a minute with nothing wrong (WLD, 30th by
// volume, changed its quote three times in 41 s), and a contract that does not
// trade has a book and no last price, so no complete quote.
func TestIntegrationTickersEveryContract(t *testing.T) {
	c := newIntegrationClient(t)
	setup, cancelSetup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSetup()
	markets, err := c.Markets(setup)
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	var symbols []string
	for _, m := range markets {
		if m.MarketType == domain.MarketTypePerpetual && m.SettleAsset == "USDT" && m.TradingStatus == domain.TradingStatusTrading {
			symbols = append(symbols, m.Symbol)
		}
	}
	if len(symbols) < 200 {
		t.Fatalf("%d USDT perpetuals trade, want at least 200 to spread over connections", len(symbols))
	}
	volumes, err := c.volumes(setup)
	if err != nil {
		t.Fatalf("24 h volumes: %v", err)
	}
	ranked := rankByVolume(symbols, volumes)
	quiet := ranked[150]
	connections := len(planBookShards(ranked, bookRatePerContract, c.bookBudget))
	t.Logf("%d contracts over %d connections; the contract 150th by volume is %s", len(symbols), connections, quiet)

	ctx, cancel := context.WithTimeout(context.Background(), everyContractWindow)
	defer cancel()
	ch, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	stream := venuetest.ReadStream(ctx, ch)

	moving := venuetest.Symbols // BTC and ETH
	obs := venuetest.ObserveMerged(context.Background(), venuetest.Replay(stream), moving, integrationMinUpdates)
	for _, err := range obs.Unquoted {
		t.Errorf("merged ticker published without a quote: %v", err)
	}
	for _, err := range obs.Regressions {
		t.Errorf("merged ticker lost a quote it had: %v", err)
	}
	for _, msg := range obs.Shortfalls(moving, integrationMinUpdates, everyContractWindow) {
		t.Error(msg)
	}
	for _, symbol := range moving {
		t.Logf("quote cadence %s", venuetest.MeasureQuoteCadence(stream, symbol))
		if err := venuetest.CheckQuoteCadence(exchangeID, symbol, stream); err != nil {
			t.Error(err)
		}
		// A real-time stream gives BTC and ETH hundreds of messages a second,
		// and the aggregate gave each one in five seconds.
		if got := venuetest.MeasureQuoteCadence(stream, symbol).Messages; got < 20*integrationBookUpdates {
			t.Errorf("%s: %d messages in %s over %d connections, want a real-time stream's", symbol, got, everyContractWindow, connections)
		}
	}

	booked := map[string]bool{}
	for _, tk := range stream {
		if tk.Bid.IsPositive() && tk.Ask.IsPositive() {
			booked[tk.Symbol] = true
		}
	}
	if !booked[quiet] {
		t.Errorf("%s, 150th of %d by volume, had no book in %s", quiet, len(symbols), everyContractWindow)
	}
	var silent []string
	for _, symbol := range ranked[:200] {
		if !booked[symbol] {
			silent = append(silent, symbol)
		}
	}
	t.Logf("%d of the %d contracts had a book in %s; %d of the 200 most traded had none: %v", len(booked), len(symbols), everyContractWindow, len(silent), silent)
	if len(silent) > 10 {
		t.Errorf("%d of the 200 most traded contracts had no book in %s, want at most 10 (a connection that Binance closed, or never subscribed): %v",
			len(silent), everyContractWindow, silent)
	}
}

// TestIntegrationTickers asserts what the adapter emits after merging the two
// streams: nothing for a symbol before its book (issue #31), each symbol
// reaches complete quotes, and never loses one once it has it.
func TestIntegrationTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	ch, err := c.Tickers(ctx, venuetest.Symbols)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	// The whole window is read: the merge checks stop at the quotes they need,
	// and the quote cadence is measured over all of it (issue #253).
	stream := venuetest.ReadStream(ctx, ch)
	obs := venuetest.ObserveMerged(context.Background(), venuetest.Replay(stream), venuetest.Symbols, integrationMinUpdates)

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
	for _, msg := range obs.Shortfalls(venuetest.Symbols, integrationMinUpdates, integrationWindow) {
		t.Error(msg)
	}
	for _, symbol := range venuetest.Symbols {
		t.Logf("merged ticker %s: %d complete quotes, %d without a price before the first", symbol, obs.Valid[symbol], obs.Partial[symbol])
	}
	t.Logf("quote cadence %s", venuetest.MeasureQuoteCadence(stream, venuetest.CadenceSymbol))
	if err := venuetest.CheckQuoteCadence(exchangeID, venuetest.CadenceSymbol, stream); err != nil {
		t.Error(err)
	}
}

// TestIntegrationFetchOrderBook asserts the order book call depth at size is
// worked out from (issues #74, #175): both sides hold levels, best price first,
// the best bid is below the best ask, and the book carries the venue's time,
// which is recent.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)

	fixture := make(map[string]ccxt.OrderBook, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		raw, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(venuetest.BookLevels))
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		if err := venuetest.ValidateOrderBook(base.MapOrderBook(raw, symbol, now), symbol, now); err != nil {
			t.Error(err)
		}
		fixture[symbol] = raw

		// The adapter's own call, at as many levels as the private e2e asks
		// for, which is not a number
		// Binance's endpoint takes.
		ob, err := c.FetchOrderBook(context.Background(), symbol, 200)
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		if err := venuetest.ValidateOrderBook(ob, symbol, time.Now().UTC()); err != nil {
			t.Error(err)
		}
		if len(ob.Bids) > 200 || len(ob.Asks) > 200 {
			t.Errorf("order book %s has %d bids and %d asks, want at most the 200 asked for", symbol, len(ob.Bids), len(ob.Asks))
		}
	}
	recording.Add(t, "order_book.json", fixture)
}

// runStarted ends the history window the recording holds, so that nothing in it
// is later than the tickers this run observes, which replay dates the recording
// by.
var runStarted = time.Now().UTC()

// TestIntegrationFundingSettlements asserts the funding history call ->
// domain.FundingSettlement for BTC/USDT:USDT and ETH/USDT:USDT (issue #168): the
// settlements of eight days with none missing, the same ones when the venue is
// read in small pages, and a long window whole at the page size the adapter asks
// for. An empty window is empty, and an unknown symbol an error.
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
	fixture := make(map[string][]ccxt.FundingRateHistory, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		whole, err := c.FundingSettlements(ctx, symbol, since, runStarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := venuetest.ValidateFundingHistory(whole, exchangeID, symbol, since, runStarted); err != nil {
			t.Fatal(err)
		}

		c.historyPage = 5
		paged, err := c.FundingSettlements(ctx, symbol, since, runStarted)
		c.historyPage = historyPageMax
		if err != nil {
			t.Fatalf("in pages of 5: %v", err)
		}
		if !reflect.DeepEqual(paged, whole) {
			t.Errorf("funding history %s: pages of 5 give %d settlements, one page %d: %v / %v", symbol, len(paged), len(whole), paged, whole)
		}

		// Further back than a venue keeps in one small page.
		long := runStarted.Add(-80 * 24 * time.Hour)
		rows, err := c.FundingSettlements(ctx, symbol, long, runStarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := venuetest.ValidateFundingHistory(rows, exchangeID, symbol, long, runStarted); err != nil {
			t.Errorf("over 80 days: %v", err)
		}

		// The second after a settlement has none.
		after := whole[len(whole)-1].SettledAt.Add(time.Second)
		none, err := c.FundingSettlements(ctx, symbol, after, after.Add(time.Second))
		if err != nil || none == nil || len(none) != 0 {
			t.Errorf("funding history %s of an empty window: %#v, %v, want an empty slice", symbol, none, err)
		}

		raw, err := c.historyRows(ctx, symbol, w)
		if err != nil {
			t.Fatal(err)
		}
		fixture[symbol] = raw
	}

	if _, err := c.FundingSettlements(ctx, "NOSUCH/USDT:USDT", since, runStarted); err == nil {
		t.Error("funding history of an unknown symbol: no error")
	}

	recording.Add(t, "funding_history.json", fixture)
}

// TestIntegrationAllFundingSettlements asserts the history call without a
// symbol: every contract's settlements of a day, which is several pages, in
// order, for BTC and ETH what the call for one symbol gives, and the same with
// pages too small for the busiest time, which is then read from both its ends:
// the request with an end and no start.
func TestIntegrationAllFundingSettlements(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Ended long enough ago to be published in full.
	until := runStarted.Add(-15 * time.Minute)
	since := until.Add(-24 * time.Hour)
	all, err := c.AllFundingSettlements(ctx, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) <= historyPageMax {
		t.Fatalf("a day of every contract is %d settlements, want more than one page of %d", len(all), historyPageMax)
	}
	bySymbol := map[string][]domain.FundingSettlement{}
	for i, s := range all {
		if i > 0 {
			before := all[i-1]
			if c := s.SettledAt.Compare(before.SettledAt); c < 0 || (c == 0 && s.Symbol <= before.Symbol) {
				t.Fatalf("out of order or twice at %d: %+v after %+v", i, s, before)
			}
		}
		if s.ExchangeID != exchangeID || !strings.Contains(s.Symbol, "/") || s.SettledAt.Before(since.Truncate(time.Second)) || s.SettledAt.After(until) {
			t.Fatalf("settlement %+v", s)
		}
		bySymbol[s.Symbol] = append(bySymbol[s.Symbol], s)
	}
	t.Logf("AllFundingSettlements: %d settlements of %d symbols in 24h", len(all), len(bySymbol))

	for _, symbol := range venuetest.Symbols {
		one, err := c.FundingSettlements(ctx, symbol, since, until)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(bySymbol[symbol], one) {
			t.Errorf("%s: the call for every contract gives %v, for this one %v", symbol, bySymbol[symbol], one)
		}
	}

	// A page smaller than the busiest time makes sure that restOfInstant reads
	// it, however many contracts settle together when this runs.
	busiest := busiestTime(ctx, t, c, since, until)
	c.historyPage = busiest * 3 / 4
	paged, err := c.AllFundingSettlements(ctx, since, until)
	pageSize := c.historyPage
	c.historyPage = historyPageMax
	if err != nil {
		t.Fatalf("in pages of %d, with %d contracts at one time: %v", pageSize, busiest, err)
	}
	if !reflect.DeepEqual(paged, all) {
		t.Errorf("pages of %d give %d settlements, pages of %d give %d", pageSize, len(paged), historyPageMax, len(all))
	}
}

// busiestTime is the most contracts Binance settled at one millisecond from
// since through until.
func busiestTime(ctx context.Context, t *testing.T, c *Client, since, until time.Time) int {
	t.Helper()
	w, err := ccxtutil.NewHistoryWindow(since, until)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := c.historyRows(ctx, "", w)
	if err != nil {
		t.Fatal(err)
	}
	contracts := map[int64]map[string]bool{}
	busiest := 0
	for _, row := range rows {
		at := *row.Timestamp
		if contracts[at] == nil {
			contracts[at] = map[string]bool{}
		}
		contracts[at][nativeSymbol(row)] = true
		busiest = max(busiest, len(contracts[at]))
	}
	t.Logf("AllFundingSettlements: at most %d contracts settled at one millisecond", busiest)
	return busiest
}
