//go:build integration

// Package htx integration tests call HTX's real public REST and WebSocket
// endpoints (issue #244). They need network egress that reaches api.hbdm.vn, and
// are gated behind the "integration" build tag so `go test ./...` never dials the
// network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/htx/...
//
// There is one test per CCXT call the adapter makes (FetchMarkets with
// swap_query_elements, FetchTickers, WatchTicker, FetchFundingRate,
// FetchOrderBook, FetchFundingRateHistory), each asserting the raw CCXT response
// and its mapping to the domain model, one on the adapter's own merged Tickers
// stream, and one on what the adapter assumes of HTX's volumes. The raw responses are recorded under
// testdata/fixtures/ for the replay e2e only when the whole run passes and
// observed every file; a failing run, or one narrowed with -run, records nothing.
package htx

import (
	"context"
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/venuetest"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

const (
	integrationWindow     = 30 * time.Second
	integrationMinUpdates = 3
)

// integrationNativeIDs is HTX's own contract name for each symbol.
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "BTC-USDT",
	"ETH/USDT:USDT": "ETH-USDT",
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
// reads the contract size of each from them.
func loadMarkets(t *testing.T, c *Client) {
	t.Helper()
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
}

// seenLabels are every label HTX's contract list held on 2026-12-27. One that is
// new may name a kind of asset: its contracts have no class until it is placed
// (ccxtutil.AssetClassOf).
var seenLabels = []string{"commodities", "common", "globalindex", "hot", "indices", "new", "stock", "stockindex", "tradfi"}

// TestIntegrationFetchMarkets asserts the contract list the adapter reads, with
// the funding bounds it adds -> domain.Market for BTC/USDT:USDT and
// ETH/USDT:USDT: present, linear perpetual, positive contract size, fees
// present, native id matching HTX's own contract name, trading crypto, and a
// minimum order of one contract (issue #49). Over every contract it asserts
// that there is no label it has not seen, that orders are whole contracts, and
// that the two calls name the same contracts.
//
// It does not call venuetest.CheckAssetClasses, which fails on any contract
// without a class: HTX marks no contract as a coin, so some have none on
// purpose. The log names them, and the ones taken as pre-market.
func TestIntegrationFetchMarkets(t *testing.T) {
	c := newIntegrationClient(t)

	raw, err := c.contracts()
	if err != nil {
		t.Fatalf("contracts: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("the contract list is empty")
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
		if mapped.TradingStatus != domain.TradingStatusTrading || mapped.AssetClass != domain.AssetClassCrypto {
			t.Errorf("market %s: trading status %s, asset class %s, want trading crypto", symbol, mapped.TradingStatus, mapped.AssetClass)
		}
		if one := decimal.NewFromInt(1); !mapped.MinAmount.Equal(one) || !mapped.AmountStep.Equal(one) {
			t.Errorf("market %s: min amount %s and step %s, want one contract", symbol, mapped.MinAmount, mapped.AmountStep)
		}
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s min_amount=%s min_cost=%s taker=%s maker=%s",
			symbol, ccxtutil.DerefString(rawMarket.Id), mapped.ContractSize, mapped.AmountStep, mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee)
	}
	t.Logf("FetchMarkets: %d markets", len(raw))

	venuetest.CheckTradingStatuses(t, exchangeID, raw)

	var preMarket []string
	for _, m := range raw {
		if !hasFunding(m) {
			continue
		}
		id := ccxtutil.DerefString(m.Id)
		info, ok := m.Info.(map[string]any)
		if !ok {
			t.Errorf("%s: info is a %T, want the venue's raw contract", id, m.Info)
			continue
		}
		labels, ok := info["labels"].([]any)
		if !ok {
			t.Errorf("%s: labels = %v, want a list: its asset class is read from it", id, info["labels"])
		}
		for _, l := range labels {
			if !slices.Contains(seenLabels, text(l)) {
				t.Errorf("%s has the label %q, which is new: does it name a kind of asset?", id, text(l))
			}
		}
		if info["create_date"] == nil {
			t.Errorf("%s has no create_date", id)
		}
		if text(info["volume_precision"]) != "0" {
			t.Errorf("%s: volume_precision = %v, want 0: the adapter takes orders to be whole contracts", id, info["volume_precision"])
		}
		// CCXT keeps the venue's numbers as it wrote them ("1.000000000000000000").
		if v, err := decimal.NewFromString(text(info["min_order_volume"])); err != nil || !v.IsPositive() {
			t.Errorf("%s: min_order_volume = %v, want a positive number of contracts", id, info["min_order_volume"])
		}
		if status, _ := ccxtutil.TradingStatusOf(exchangeID, m); status == domain.TradingStatusPreMarket {
			preMarket = append(preMarket, id)
		}
	}
	t.Logf("taken as pre-market, their funding rate being fixed: %v", preMarket)

	crypto, tradfi, unclassed := venuetest.AssetClassCoverage(exchangeID, raw)
	t.Logf("active USDT perpetuals by asset class: %d crypto, %d tradfi, %d unknown %v", crypto, tradfi, len(unclassed), unclassed)
	if crypto == 0 || tradfi == 0 {
		t.Errorf("%d crypto and %d tradfi contracts, want some of each", crypto, tradfi)
	}

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationVolumeCountsBothSides asserts what ccxtutil halves HTX's
// volume_24h for: its volumes count the buyer's side and the seller's, so that
// every one is an even number of contracts. Were HTX to count a trade once, some
// minute's would be odd.
func TestIntegrationVolumeCountsBothSides(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	for _, symbol := range venuetest.Symbols {
		candles, err := c.api.FetchOHLCV(symbol, ccxt.WithFetchOHLCVTimeframe("1m"), ccxt.WithFetchOHLCVLimit(500))
		if err != nil {
			t.Fatalf("FetchOHLCV %s: %v", symbol, err)
		}
		size := c.markets.ContractSize(symbol)
		traded, odd := 0, 0
		for _, candle := range candles {
			contracts := decimal.NewFromFloat(candle.Volume).Div(size).Round(0)
			if contracts.IsZero() {
				continue
			}
			traded++
			if !contracts.Mod(decimal.NewFromInt(2)).IsZero() {
				odd++
			}
		}
		t.Logf("%s: %d of %d one-minute candles with trades hold an odd number of contracts", symbol, odd, traded)
		if traded < 100 {
			t.Errorf("%s: only %d candles with trades, too few to tell", symbol, traded)
		}
		if odd > 0 {
			t.Errorf("%s: %d candles hold an odd number of contracts: HTX may count each trade once now, and volume_24h must not be halved", symbol, odd)
		}
	}
}

// TestIntegrationFetchFundingRate asserts FetchFundingRate -> domain.FundingRate
// for BTC/USDT:USDT and ETH/USDT:USDT: known interval, next funding time in the
// future, rate within a sanity bound. It then makes one poll the way the adapter
// does, for every contract: no rate may be missing, and none may have an unknown
// interval, which would keep it out of every opportunity.
func TestIntegrationFetchFundingRate(t *testing.T) {
	c := newIntegrationClient(t)

	markets, err := c.api.FetchMarkets()
	if err != nil {
		t.Fatalf("FetchMarkets: %v", err)
	}
	fixture := make(map[string]ccxt.FundingRate, len(venuetest.Symbols))
	listed := 0
	for _, m := range markets {
		if hasFunding(m) {
			listed++
		}
		symbol := ccxtutil.DerefString(m.Symbol)
		if !slices.Contains(venuetest.Symbols, symbol) {
			continue
		}
		raw, err := c.fetchFundingRate(0, m)
		if err != nil {
			t.Fatalf("FetchFundingRate %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		mapped := mapFundingRate(raw, now)
		if err := venuetest.ValidateFundingRate(raw, mapped, now); err != nil {
			t.Errorf("funding rate %s: %v", symbol, err)
		}
		// The settlement to come, not the one after it.
		if ahead := mapped.NextFundingTime.Sub(now); ahead > time.Duration(mapped.IntervalHours)*time.Hour {
			t.Errorf("funding rate %s: the next settlement is %s ahead, over the interval of %d h", symbol, ahead, mapped.IntervalHours)
		}
		info, _ := m.Info.(map[string]any)
		t.Logf("funding rate %s: %s every %d h, next at %s; the reply's next_funding_time is %q and the contract's settlement_period %q",
			symbol, mapped.Rate, mapped.IntervalHours, mapped.NextFundingTime, venuetest.InfoValue(raw, "next_funding_time"), text(info["settlement_period"]))
		fixture[symbol] = raw
	}
	recording.Add(t, "funding_rates.json", fixture)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ch := make(chan domain.FundingRate, listed)
	started := time.Now()
	c.pollFundingRates(ctx, pacer.New(fundingRequests, time.Second), ch)
	took := time.Since(started).Round(time.Second)
	close(ch)
	var rates []domain.FundingRate
	for fr := range ch {
		rates = append(rates, fr)
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(rates)
	t.Logf("one poll: %d of %d contracts in %s, interval known=%d unknown=%d %v", len(rates), listed, took, known, unknown, unknownSymbols)
	if len(rates) != listed {
		t.Errorf("one poll read %d of %d contracts", len(rates), listed)
	}
	if unknown > 0 {
		t.Errorf("%d contracts have no funding interval: %v", unknown, unknownSymbols)
	}
	if took > fundingPollDefault {
		t.Errorf("one poll took %s, longer than the %s between two", took, fundingPollDefault)
	}
}

// TestIntegrationFetchTickers asserts the price list the adapter polls:
// FetchTickers -> domain.Ticker with a last price for every contract, and none of
// the list's bid or ask, since those come from the book stream. Its 24 h change is
// not verified (issue #31), so none is served.
func TestIntegrationFetchTickers(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	all, err := c.api.FetchTickers()
	if err != nil {
		t.Fatalf("FetchTickers: %v", err)
	}
	t.Logf("FetchTickers: %d tickers", len(all.Tickers))

	fixture := make(map[string]ccxt.Ticker, len(venuetest.Symbols))
	now := time.Now().UTC()
	for _, symbol := range venuetest.Symbols {
		raw, ok := all.Tickers[symbol]
		if !ok {
			t.Errorf("ticker %s: not present in FetchTickers response", symbol)
			continue
		}
		fixture[symbol] = raw
		mapped := mapPrice(raw, now)
		if err := venuetest.ValidatePrice(raw, mapped); err != nil {
			t.Error(err)
		}
		if mapped.Change24h.Valid {
			t.Errorf("ticker %s: change_24h is served (%s) but HTX's is not verified", symbol, mapped.Change24h.Decimal)
		}
		if !mapped.Volume24h.IsPositive() {
			t.Errorf("ticker %s: volume_24h is %s, want positive", symbol, mapped.Volume24h)
		}
		if ccxtutil.HasBook(mapped) {
			t.Errorf("ticker %s: the price list's quote is served", symbol)
		}
	}

	recording.Add(t, "tickers.json", fixture)
}

// mapRawBook maps a raw book update as the adapter does.
func mapRawBook(c *Client, raw ccxt.Ticker) domain.Ticker {
	return mapBidAsk(raw, time.Now().UTC(), c.markets.ContractSize(ccxtutil.DerefString(raw.Symbol)))
}

// TestIntegrationWatchTicker asserts the book stream: WatchTicker on the .bbo
// channel -> domain.Ticker (bid/ask only) for a symbol at a time. Every update
// must carry an exchange timestamp, a positive, uncrossed bid/ask and sizes that
// are the venue's contracts times the contract size: the freshness of an HTX quote
// is this stream's.
func TestIntegrationWatchTicker(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	t.Cleanup(func() { api.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	next := 0
	watch := func() (ccxt.Tickers, error) {
		symbol := venuetest.Symbols[next%len(venuetest.Symbols)]
		next++
		raw, err := api.WatchTicker(symbol)
		return ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: raw}}, err
	}
	obs := venuetest.Observe(ctx, venuetest.Symbols, integrationMinUpdates, watch,
		func(raw ccxt.Ticker) (string, error) {
			mapped := mapRawBook(c, raw)
			if err := venuetest.CheckTopOfBookSizes(exchangeID, raw, mapped, c.markets.ContractSize(mapped.Symbol)); err != nil {
				return mapped.Symbol, err
			}
			return mapped.Symbol, venuetest.ValidateBidAsk(raw, mapped)
		})

	for _, err := range obs.Invalid {
		t.Errorf("bid/ask stream update: %v", err)
	}
	for _, msg := range obs.Shortfalls("bid/ask stream", venuetest.Symbols, integrationMinUpdates, integrationWindow) {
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
// worked out from (issue #175): both sides hold levels, best price first, the
// best bid is below the best ask, and the book carries the venue's time, which
// is recent. HTX serves 20 or 150 unmerged levels.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)
	// The unit trap: a level is in contracts, and HTX's contract is not one
	// unit of the base asset. Read as base units its book would be far too deep.
	loadMarkets(t, c)

	fixture := make(map[string]ccxt.OrderBook, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		raw, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookParams(map[string]any{"type": bookType(venuetest.BookLevels)}))
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		if err := venuetest.ValidateOrderBook(base.MapOrderBook(raw, symbol, now), symbol, now); err != nil {
			t.Error(err)
		}
		// Recorded at the depth the API reads, as the other venues' are: what
		// internal/pkg/depth's tests bound is fifty levels.
		raw.Bids, raw.Asks = raw.Bids[:min(len(raw.Bids), venuetest.BookLevels)], raw.Asks[:min(len(raw.Asks), venuetest.BookLevels)]
		fixture[symbol] = raw

		for _, levels := range []int{5, 20, 50, 150} {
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
		if size := c.markets.ContractSize(symbol); !size.IsPositive() || size.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: contract size = %s, want the fraction of the base asset one contract holds", symbol, size)
		}

		deep, err := c.FetchOrderBook(context.Background(), symbol, 1000)
		if err != nil {
			t.Fatalf("FetchOrderBook %s at 1000 levels: %v", symbol, err)
		}
		if len(deep.Bids) > 150 || len(deep.Asks) > 150 {
			t.Errorf("order book %s has %d bids and %d asks, want at most 150", symbol, len(deep.Bids), len(deep.Asks))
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
// of eight days with none missing, and a window of more than one page (HTX
// returns the newest 100 rows at most) whole. An empty window is
// empty, and an unknown symbol an error.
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

		// More than a page: 80 days of 8 h settlements are 240 rows.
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
