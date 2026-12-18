//go:build integration

// Package aster integration tests call Aster's real public REST and WebSocket
// endpoints (issue #243). They need network egress that reaches fapi.asterdex.com,
// sapi.asterdex.com and fstream.asterdex.com, and are gated behind the
// "integration" build tag so `go test ./...` never dials the network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/aster/...
//
// There is one test per CCXT call the adapter makes (FetchMarkets, FetchTickers,
// FetchFundingRates with FetchFundingIntervals, FetchOrderBook,
// FetchFundingRateHistory), each asserting the raw CCXT response and its mapping
// to the domain model; one on the adapter's own connection to the book stream,
// which CCXT is not used for; and two on the merged Tickers stream. The raw
// responses are recorded under testdata/fixtures/ for the replay e2e only when
// the whole run passes and observed every file; a failing run, or one narrowed
// with -run, records nothing.
package aster

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
)

const (
	integrationWindow     = 30 * time.Second
	integrationMinUpdates = 3
	// everyContractWindow is how long the load of every contract is read: long
	// enough for the quiet contracts to have moved.
	everyContractWindow = 45 * time.Second
)

// integrationNativeIDs is Aster's own contract name for each symbol.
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
	return New(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// loadMarkets loads the markets as the adapter does before it reads quotes: it
// reads the contract size and id of each from them.
func loadMarkets(t *testing.T, c *Client) {
	t.Helper()
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
}

// swaps are the perpetuals of a FetchMarkets response, which also lists Aster's
// spot markets.
func swaps(raw []ccxt.MarketInterface) []ccxt.MarketInterface {
	var out []ccxt.MarketInterface
	for _, m := range raw {
		if ccxtutil.DerefString(m.Type) == swapType {
			out = append(out, m)
		}
	}
	return out
}

// TestIntegrationFetchMarkets asserts FetchMarkets -> domain.Market for
// BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual, positive contract
// size, fees present, trading and crypto, and the native id Aster names them by.
// It checks the asset class and trading status of every USDT perpetual, and that
// the adapter's Markets lists the perpetuals and nothing else.
func TestIntegrationFetchMarkets(t *testing.T) {
	c := newIntegrationClient(t)

	raw, err := c.api.FetchMarkets()
	if err != nil {
		t.Fatalf("FetchMarkets: %v", err)
	}
	perps := swaps(raw)
	if len(perps) == 0 {
		t.Fatal("FetchMarkets returned no perpetuals")
	}
	// CCXT reads the spot markets with them. The adapter leaves them out.
	if len(perps) == len(raw) {
		t.Logf("FetchMarkets now lists no spot market: the adapter's filter of them may no longer be needed")
	}

	bySymbol := make(map[string]ccxt.MarketInterface, len(perps))
	for _, m := range perps {
		if m.Symbol != nil {
			bySymbol[*m.Symbol] = m
		}
	}

	fixture := make(map[string]ccxt.MarketInterface, len(venuetest.Symbols))
	now := time.Now().UTC()
	for _, symbol := range venuetest.Symbols {
		rawMarket, ok := bySymbol[symbol]
		if !ok {
			t.Errorf("market %s: not present in FetchMarkets response (count=%d)", symbol, len(perps))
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
		if mapped.TradingStatus != domain.TradingStatusTrading || mapped.AssetClass != domain.AssetClassCrypto {
			t.Errorf("market %s: trading status %s, asset class %s, want trading crypto", symbol, mapped.TradingStatus, mapped.AssetClass)
		}
		if !mapped.ContractSize.Equal(decimal.NewFromInt(1)) {
			t.Errorf("market %s: contract size %s, want 1 (Aster's amounts are base units)", symbol, mapped.ContractSize)
		}
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s min_amount=%s min_cost=%s taker=%s maker=%s",
			symbol, ccxtutil.DerefString(rawMarket.Id), mapped.ContractSize, mapped.AmountStep, mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee)
	}
	t.Logf("FetchMarkets: %d markets, %d perpetuals", len(raw), len(perps))

	venuetest.CheckAssetClasses(t, exchangeID, perps)
	venuetest.CheckTradingStatuses(t, exchangeID, perps)

	// What the adapter serves: perpetuals only, each with a class and a state.
	listed, err := c.Markets(context.Background())
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	if len(listed) != len(perps) {
		t.Errorf("Markets lists %d markets, FetchMarkets has %d perpetuals", len(listed), len(perps))
	}
	for _, m := range listed {
		if m.MarketType != domain.MarketTypePerpetual {
			t.Errorf("Markets lists %s of type %s, want perpetuals only", m.Symbol, m.MarketType)
			break
		}
	}

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates with
// FetchFundingIntervals -> domain.FundingRate for BTC/USDT:USDT and
// ETH/USDT:USDT: a known interval, a next funding time in the future, a rate
// within a sanity bound. It makes the calls the way the adapter does, for every
// contract: the rate call states no interval, so every row of a market must get
// the one fundingInfo reports, and none may reach the collector without a
// payment time.
func TestIntegrationFetchFundingRates(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	rates, err := c.api.FetchFundingRates()
	if err != nil {
		t.Fatalf("FetchFundingRates: %v", err)
	}
	if len(rates.FundingRates) == 0 {
		t.Fatal("FetchFundingRates returned no funding rates")
	}
	intervals, err := c.api.FetchFundingIntervals()
	if err != nil {
		t.Fatalf("FetchFundingIntervals: %v", err)
	}
	if len(intervals.FundingRates) == 0 {
		t.Fatal("FetchFundingIntervals returned no intervals")
	}

	now := time.Now().UTC()
	bySymbol := make(map[string]ccxt.FundingRate, len(rates.FundingRates))
	var mappedAll []domain.FundingRate
	statesInterval, unlisted := 0, 0
	for _, fr := range rates.FundingRates {
		if fr.Symbol == nil {
			continue
		}
		if fr.Interval != nil {
			statesInterval++
		}
		if !hasMarket(fr) {
			unlisted++
			continue
		}
		fr = withReportedInterval(fr, intervals.FundingRates)
		bySymbol[*fr.Symbol] = fr
		mappedAll = append(mappedAll, mapFundingRate(fr, now))
	}
	if statesInterval > 0 {
		t.Logf("%d rows of FetchFundingRates now state an interval: the merge with fundingInfo may no longer be needed", statesInterval)
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("FetchFundingRates: %d rows of markets (%d ids that are no market left out), interval known=%d unknown=%d %v",
		len(mappedAll), unlisted, known, unknown, unknownSymbols)
	if unknown > 0 {
		t.Errorf("%d rows of markets have no funding interval: %v", unknown, unknownSymbols)
	}
	noTime := 0
	for _, fr := range mappedAll {
		if fr.NextFundingTime.IsZero() {
			noTime++
		}
	}
	if noTime > 0 {
		t.Errorf("%d rows of markets map to no next funding time", noTime)
	}

	fixture := make(map[string]ccxt.FundingRate, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		rawRate, ok := bySymbol[symbol]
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

// hasMarket reports whether CCXT resolved a row to a market: the unified symbol
// of a perpetual holds a colon, and the id of one that is none is left as is.
func hasMarket(fr ccxt.FundingRate) bool {
	for _, r := range ccxtutil.DerefString(fr.Symbol) {
		if r == ':' {
			return true
		}
	}
	return false
}

// TestIntegrationFetchTickers asserts the price list the adapter polls:
// FetchTickers -> domain.Ticker with a last price and volume for every contract
// and no bid or ask, which come from the book stream. Its 24 h change is checked
// against the venue's own open and last prices (issue #243).
func TestIntegrationFetchTickers(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	all, err := c.api.FetchTickers()
	if err != nil {
		t.Fatalf("FetchTickers: %v", err)
	}
	t.Logf("FetchTickers: %d tickers", len(all.Tickers))
	if len(all.Tickers) < 100 {
		t.Errorf("FetchTickers returned %d tickers, want every contract's", len(all.Tickers))
	}

	fixture := make(map[string]ccxt.Ticker, len(venuetest.Symbols))
	now := time.Now().UTC()
	for _, symbol := range venuetest.Symbols {
		raw, ok := all.Tickers[symbol]
		if !ok {
			t.Errorf("ticker %s: not present in FetchTickers response", symbol)
			continue
		}
		fixture[symbol] = raw
		mapped := mapTicker(raw, now)
		if err := venuetest.ValidatePrice(raw, mapped); err != nil {
			t.Error(err)
		}
		if err := venuetest.CheckChange24h(exchangeID, raw, mapped); err != nil {
			t.Error(err)
		}
		if !mapped.Volume24h.IsPositive() {
			t.Errorf("ticker %s: volume_24h is %s, want positive", symbol, mapped.Volume24h)
		}
		if mapped.Bid.IsPositive() || mapped.Ask.IsPositive() {
			t.Errorf("ticker %s: the price list carries a bid or ask (%s/%s): the old adapter's read of it never moved a quote, so check what the book stream is for",
				symbol, mapped.Bid, mapped.Ask)
		}
	}

	recording.Add(t, "tickers.json", fixture)
}

// bookWatch connects the adapter's own book connection to the real stream for
// symbols and returns it as the kind of watch call venuetest.Observe drives.
func bookWatch(t *testing.T, c *Client, symbols []string) func() (ccxt.Tickers, error) {
	t.Helper()
	ids := make(map[string]string, len(symbols))
	for _, symbol := range symbols {
		ids[symbol] = c.markets.ID(symbol)
		if ids[symbol] == "" {
			t.Fatalf("%s has no market id", symbol)
		}
	}
	conn := newBookConn(slog.New(slog.NewTextHandler(io.Discard, nil)), bookStreamURL, ids)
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

// mapRawBook maps a raw book update as the adapter does.
func mapRawBook(c *Client, raw ccxt.Ticker) domain.Ticker {
	return mapBidAsk(raw, time.Now().UTC(), c.markets.ContractSize(ccxtutil.DerefString(raw.Symbol)))
}

// TestIntegrationBookStream asserts the adapter's connection to !bookTicker for a
// symbol at a time, which stands where CCXT's WatchBidsAsks would. Every update
// must carry an exchange timestamp, a positive, uncrossed bid/ask and sizes that
// are the venue's own times the contract size: the freshness of an Aster quote is
// this stream's.
func TestIntegrationBookStream(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	obs := venuetest.Observe(ctx, venuetest.Symbols, integrationMinUpdates, bookWatch(t, c, venuetest.Symbols),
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
	for _, msg := range obs.Shortfalls("book stream", venuetest.Symbols, integrationMinUpdates, integrationWindow) {
		t.Error(msg)
	}

	recording.Add(t, "bids_asks.json", obs.First)
}

// TestIntegrationTickers asserts what the adapter emits after merging the book
// stream with the price list: nothing for a symbol before its book, each symbol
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
		if !q.Change24h.Valid {
			t.Errorf("adapter ticker %s: no change_24h, which Aster serves", q.Symbol)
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

// TestIntegrationTickersEveryContract reads the adapter as the collector uses it:
// every USDT perpetual that trades at once, on the one connection. The test above
// subscribes two contracts, but the stream carries every contract's quotes to the
// connection whatever is asked for (about 4,800 messages a second on 2026-12-18),
// and what shows only under that load is a connection the venue closes, or one
// that falls behind: its contracts go quiet and BTC's quotes arrive late.
//
// A contract's cadence is judged only for BTC and ETH, which always move: a quiet
// contract's book can stand still for a minute with nothing wrong.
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
		t.Fatalf("%d USDT perpetuals trade, want at least 200", len(symbols))
	}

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
		// A real-time stream gives BTC and ETH hundreds of messages a second.
		if got := venuetest.MeasureQuoteCadence(stream, symbol).Messages; got < 100 {
			t.Errorf("%s: %d messages in %s, want a real-time stream's", symbol, got, everyContractWindow)
		}
	}

	booked := map[string]bool{}
	for _, tk := range stream {
		if tk.Bid.IsPositive() && tk.Ask.IsPositive() {
			booked[tk.Symbol] = true
		}
	}
	var silent []string
	for _, symbol := range symbols {
		if !booked[symbol] {
			silent = append(silent, symbol)
		}
	}
	t.Logf("%d of the %d contracts had a book in %s; %d had none: %v", len(booked), len(symbols), everyContractWindow, len(silent), silent)
	// A contract that does not move has no book until it does, so some are
	// expected to be silent; a connection that was closed or never carried them
	// leaves most.
	if len(silent) > len(symbols)/10 {
		t.Errorf("%d of %d contracts had no book in %s, want at most a tenth (a connection that Aster closed, or one that fell behind): %v",
			len(silent), len(symbols), everyContractWindow, silent)
	}
}

// TestIntegrationFetchOrderBook asserts the order book call depth at size is
// worked out from (issue #175): both sides hold levels, best price first, the best
// bid is below the best ask, and the book carries the venue's time, which is
// recent. A level's amount is in base units, so the contract size is 1.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	fixture := make(map[string]ccxt.OrderBook, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		raw, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(depthLimit(venuetest.BookLevels))))
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		if err := venuetest.ValidateOrderBook(base.MapOrderBook(raw, symbol, now), symbol, now); err != nil {
			t.Error(err)
		}
		raw.Bids, raw.Asks = raw.Bids[:min(len(raw.Bids), venuetest.BookLevels)], raw.Asks[:min(len(raw.Asks), venuetest.BookLevels)]
		fixture[symbol] = raw

		for _, levels := range []int{5, 20, 50, 100} {
			ob, err := c.FetchOrderBook(context.Background(), symbol, levels)
			if err != nil {
				t.Fatalf("FetchOrderBook %s at %d levels: %v", symbol, levels, err)
			}
			if err := venuetest.ValidateOrderBook(ob, symbol, time.Now().UTC()); err != nil {
				t.Errorf("at %d levels: %v", levels, err)
			}
			if len(ob.Bids) > levels || len(ob.Asks) > levels {
				t.Errorf("order book %s has %d bids and %d asks, want at most the %d asked for", symbol, len(ob.Bids), len(ob.Asks), levels)
			}
		}
		// A number of levels Aster does not take (it refuses 7 and 200) is served
		// from the next it does.
		for _, levels := range []int{7, 200} {
			ob, err := c.FetchOrderBook(context.Background(), symbol, levels)
			if err != nil {
				t.Fatalf("FetchOrderBook %s at %d levels: %v", symbol, levels, err)
			}
			if len(ob.Bids) != levels || len(ob.Asks) != levels {
				t.Errorf("order book %s at %d levels has %d bids and %d asks, want %d", symbol, levels, len(ob.Bids), len(ob.Asks), levels)
			}
		}
		if size := c.markets.ContractSize(symbol); !size.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: contract size = %s, want 1: the book's amounts are in base units", symbol, size)
		}
	}
	recording.Add(t, "order_book.json", fixture)
}

// runStarted ends the history window the recording holds, so that nothing in it
// is later than the tickers this run observes, which replay dates the recording
// by.
var runStarted = time.Now().UTC()

// TestIntegrationFundingSettlements asserts the funding history call ->
// domain.FundingSettlement for BTC/USDT:USDT and ETH/USDT:USDT: the settlements of
// eight days with none missing, and a window of more than one page whole (the page
// is made smaller than the venue's 1,000 so that two days of 8 h settlements are
// not enough). An empty window is empty, and an unknown symbol an error.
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

		// More than a page: 80 days of 8 h settlements are 240 rows, in three
		// pages of 100.
		paged := newIntegrationClient(t)
		paged.historyPage = 100
		long := runStarted.Add(-80 * 24 * time.Hour)
		rows, err := paged.FundingSettlements(ctx, symbol, long, runStarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := venuetest.ValidateFundingHistory(rows, exchangeID, symbol, long, runStarted); err != nil {
			t.Errorf("over 80 days: %v", err)
		}
		if len(rows) <= paged.historyPage {
			t.Errorf("over 80 days: %d settlements, want more than one page of %d", len(rows), paged.historyPage)
		}
		tail := rows[len(rows)-len(whole):]
		for i := range whole {
			if !tail[i].SettledAt.Equal(whole[i].SettledAt) || !tail[i].Rate.Equal(whole[i].Rate) {
				t.Errorf("over 80 days, the last 8 days differ from a read of 8 days: %v / %v", tail[i], whole[i])
				break
			}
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
