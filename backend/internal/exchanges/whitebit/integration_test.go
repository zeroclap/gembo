//go:build integration

// Package whitebit integration tests call WhiteBIT's real public REST and
// WebSocket endpoints (issue #337). They need network egress that reaches
// whitebit.com and wss.whitebit.com (only a non-US address has been tried), and
// are gated behind the "integration" build tag so `go test ./...` never dials the
// network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/whitebit/...
//
// There is one test per CCXT call the adapter makes (FetchMarkets, FetchTickers,
// FetchFundingRates, FetchOrderBook, FetchFundingRateHistory), each asserting the
// raw CCXT response and its mapping to the domain model; one on the adapter's own
// connection to the book stream, which CCXT is not used for, and one that holds
// its sizes to the order book's; two on the merged Tickers stream; and one that
// holds the 24 h change to the venue's own open price. The raw responses are
// recorded under testdata/fixtures/ for the replay e2e only when the whole run
// passes and observed every file; a failing run, or one narrowed with -run,
// records nothing.
package whitebit

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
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
	// everyContractWindow is how long the load of every contract is read.
	everyContractWindow = 45 * time.Second
)

// integrationNativeIDs is WhiteBIT's own market name for each symbol.
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "BTC_PERP",
	"ETH/USDT:USDT": "ETH_PERP",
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

// swaps are the perpetuals of a FetchMarkets response, which also lists
// WhiteBIT's spot markets.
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
// BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual, contract size 1,
// fees present, trading and crypto, and the native id WhiteBIT names them by. It
// checks the asset class and trading status of every USDT perpetual, and that the
// adapter's Markets lists the perpetuals and nothing else.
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
			t.Errorf("market %s: contract size %s, want 1 (WhiteBIT's amounts are base units)", symbol, mapped.ContractSize)
		}
		if !mapped.MinCost.IsPositive() || !mapped.MinAmount.IsPositive() {
			t.Errorf("market %s: min cost %s, min amount %s, want both", symbol, mapped.MinCost, mapped.MinAmount)
		}
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s min_amount=%s min_cost=%s taker=%s maker=%s",
			symbol, ccxtutil.DerefString(rawMarket.Id), mapped.ContractSize, mapped.AmountStep, mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee)
	}
	t.Logf("FetchMarkets: %d markets, %d perpetuals", len(raw), len(perps))

	venuetest.CheckAssetClasses(t, exchangeID, perps)
	venuetest.CheckTradingStatuses(t, exchangeID, perps)

	// What the adapter serves: perpetuals only, each with a class and a state.
	listedMarkets, err := c.Markets(context.Background())
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	if len(listedMarkets) != len(perps) {
		t.Errorf("Markets lists %d markets, FetchMarkets has %d perpetuals", len(listedMarkets), len(perps))
	}
	for _, m := range listedMarkets {
		if m.MarketType != domain.MarketTypePerpetual {
			t.Errorf("Markets lists %s of type %s, want perpetuals only", m.Symbol, m.MarketType)
			break
		}
	}

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates ->
// domain.FundingRate for BTC/USDT:USDT and ETH/USDT:USDT, and that every row of
// a market has an interval, a payment time, a mark price and an index price, the
// last three read from the venue's row because CCXT does not read them.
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
		if !strings.Contains(*fr.Symbol, ":") {
			unlisted++
			continue
		}
		fr = withStatedFields(fr)
		bySymbol[*fr.Symbol] = fr
		mappedAll = append(mappedAll, mapFundingRate(fr, now))
	}
	if statesInterval > 0 {
		t.Logf("%d rows of FetchFundingRates now state an interval: the read of funding_interval_minutes may no longer be needed", statesInterval)
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("FetchFundingRates: %d rows of markets (%d ids that are no market left out), interval known=%d unknown=%d %v",
		len(mappedAll), unlisted, known, unknown, unknownSymbols)
	if unknown > 0 {
		t.Errorf("%d rows of markets have no funding interval: %v", unknown, unknownSymbols)
	}
	noTime, noPrice := 0, 0
	for _, fr := range mappedAll {
		if fr.NextFundingTime.IsZero() {
			noTime++
		}
		if !fr.MarkPrice.IsPositive() || !fr.IndexPrice.IsPositive() {
			noPrice++
		}
	}
	if noTime > 0 {
		t.Errorf("%d rows of markets map to no next funding time", noTime)
	}
	if noPrice > 0 {
		t.Errorf("%d rows of markets map to no mark or index price", noPrice)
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

// TestIntegrationFetchTickers asserts the price list the adapter polls:
// FetchTickers -> domain.Ticker with a last price and volume for every contract
// and no bid or ask, which come from the book stream.
func TestIntegrationFetchTickers(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	all, err := c.api.FetchTickers()
	if err != nil {
		t.Fatalf("FetchTickers: %v", err)
	}
	t.Logf("FetchTickers: %d tickers", len(all.Tickers))
	if len(all.Tickers) < 500 {
		t.Errorf("FetchTickers returned %d tickers, want every market's", len(all.Tickers))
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
			t.Errorf("ticker %s: the price list carries a bid or ask (%s/%s), so check what the book stream is for",
				symbol, mapped.Bid, mapped.Ask)
		}
	}

	recording.Add(t, "tickers.json", fixture)
}

// change24hWindowTolerance is how far the served change may be from what the v1
// ticker's own open and last prices give, in percentage points: the two are read
// a moment apart.
var change24hWindowTolerance = decimal.RequireFromString("0.25")

// TestIntegrationChange24hWindow holds the served change_24h to the open the
// venue's v1 ticker states for 24 h ago and its last price, so that a change in
// another unit or window fails. The v4 ticker the adapter reads states no open.
func TestIntegrationChange24hWindow(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	all, err := c.api.FetchTickers()
	if err != nil {
		t.Fatalf("FetchTickers: %v", err)
	}
	for _, symbol := range venuetest.Symbols {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"https://whitebit.com/api/v1/public/ticker?market="+integrationNativeIDs[symbol], nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("v1 ticker %s: %v", symbol, err)
		}
		var reply struct {
			Result struct {
				Open decimal.Decimal `json:"open"`
				Last decimal.Decimal `json:"last"`
			} `json:"result"`
		}
		err = json.NewDecoder(res.Body).Decode(&reply)
		_ = res.Body.Close()
		if err != nil || !reply.Result.Open.IsPositive() {
			t.Fatalf("v1 ticker %s: status %d, %+v, %v", symbol, res.StatusCode, reply, err)
		}
		want := reply.Result.Last.Sub(reply.Result.Open).Mul(decimal.NewFromInt(100)).DivRound(reply.Result.Open, 6)
		got := mapTicker(all.Tickers[symbol], time.Now().UTC()).Change24h
		t.Logf("%s: served change_24h %s, the v1 ticker's open %s and last %s give %s", symbol, got.Decimal, reply.Result.Open, reply.Result.Last, want)
		if !got.Valid || got.Decimal.Sub(want).Abs().GreaterThan(change24hWindowTolerance) {
			t.Errorf("%s: change_24h %v, want %s within %s points", symbol, got, want, change24hWindowTolerance)
		}
	}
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

// TestIntegrationBookStream asserts the adapter's connection to the book stream,
// which stands where CCXT's WatchBidsAsks would. Every update must carry an
// exchange timestamp, a positive, uncrossed bid/ask and sizes that are the
// venue's own times the contract size: the freshness of a WhiteBIT quote is this
// stream's.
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

// TestIntegrationBookSizesAreTheOrderBooks holds the sizes of the stream to the
// order book's, which the depth reader takes as base units: at least once, the
// best price of a side is the same in both and so is the size at it. Books move
// between the two reads, so it tries for a while.
func TestIntegrationBookSizesAreTheOrderBooks(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	watch := bookWatch(t, c, venuetest.Symbols)

	latest := map[string]ccxt.Ticker{}
	compared := 0
	for deadline := time.Now().Add(integrationWindow); time.Now().Before(deadline); {
		update, err := watch()
		if err != nil {
			t.Fatal(err)
		}
		for symbol, book := range update.Tickers {
			latest[symbol] = book
		}
		for symbol, book := range latest {
			ob, err := c.FetchOrderBook(context.Background(), symbol, 5)
			if err != nil {
				t.Fatalf("FetchOrderBook %s: %v", symbol, err)
			}
			quote := mapRawBook(c, book)
			compared++
			for _, side := range []struct {
				price decimal.Decimal
				qty   decimal.NullDecimal
				level []base.BookLevel
			}{{quote.Bid, quote.BidQty, ob.Bids}, {quote.Ask, quote.AskQty, ob.Asks}} {
				if len(side.level) > 0 && side.qty.Valid && side.level[0].Price.Equal(side.price) && side.level[0].Amount.Equal(side.qty.Decimal) {
					t.Logf("%s: the stream's %s at %s is the order book's, after %d reads", symbol, side.qty.Decimal, side.price, compared)
					return
				}
			}
		}
	}
	t.Errorf("no size of the stream matched the order book's at the same price in %d reads over %s: check the unit of the stream's sizes", compared, integrationWindow)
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
			t.Errorf("adapter ticker %s: no change_24h, which WhiteBIT serves", q.Symbol)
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
// every USDT perpetual that trades at once. The connection receives every market
// of the exchange whatever is asked for, and on subscribing the venue sends each
// market's book, so nearly every contract has one.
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
		// BTC's and ETH's books change several times a second.
		if got := venuetest.MeasureQuoteCadence(stream, symbol).Messages; got < 50 {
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
	if len(silent) > len(symbols)/10 {
		t.Errorf("%d of %d contracts had no book in %s, want at most a tenth (a connection that was closed, or one that fell behind): %v",
			len(silent), len(symbols), everyContractWindow, silent)
	}
}

// TestIntegrationFetchOrderBook asserts the order book call depth at size is
// worked out from (issue #175): both sides hold levels, best price first, the
// best bid is below the best ask, and the book carries the venue's time, which is
// recent. A level's amount is in base units, so the contract size is 1.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	fixture := make(map[string]ccxt.OrderBook, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		raw, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(venuetest.BookLevels)))
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		if err := venuetest.ValidateOrderBook(base.MapOrderBook(raw, symbol, now), symbol, now); err != nil {
			t.Error(err)
		}
		raw.Bids, raw.Asks = raw.Bids[:min(len(raw.Bids), venuetest.BookLevels)], raw.Asks[:min(len(raw.Asks), venuetest.BookLevels)]
		fixture[symbol] = raw

		for _, levels := range []int{5, 20, 50, 100, 500} {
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
// domain.FundingSettlement for BTC/USDT:USDT and ETH/USDT:USDT: the settlements
// of eight days with none missing, and a window of more than one page whole. An
// empty window is empty, and an unknown symbol an error.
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

		// More than a page of 100: 80 days are 240 rows at 8 h, and more at a
		// shorter interval.
		long := runStarted.Add(-80 * 24 * time.Hour)
		rows, err := c.FundingSettlements(ctx, symbol, long, runStarted)
		if err != nil {
			t.Fatal(err)
		}
		if err := venuetest.ValidateFundingHistory(rows, exchangeID, symbol, long, runStarted); err != nil {
			t.Errorf("over 80 days: %v", err)
		}
		if len(rows) <= historyPageMax {
			t.Errorf("over 80 days: %d settlements, want more than one page of %d", len(rows), historyPageMax)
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
