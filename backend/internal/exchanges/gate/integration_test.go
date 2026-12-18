//go:build integration

// Package gate integration tests call Gate's real public REST/WebSocket
// endpoints (issue #27). They need network egress that reaches api.gateio.ws
// and fx-ws.gateio.ws directly, including WebSocket upgrades, and are gated
// behind the "integration" build tag so `go test ./...` never dials the
// network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/gate/...
//
// There is one test per CCXT call the adapter makes (FetchMarkets,
// FetchFundingRates, FetchOrderBook, WatchTickers, WatchBidsAsks), each
// asserting the raw CCXT response and its mapping to the domain model, and one
// on the adapter's own merged Tickers stream. The raw responses are recorded
// under testdata/fixtures/ for the replay e2e (issue #7) only when the whole
// run passes and observed every file; a failing run, or one narrowed with
// -run, records nothing.
package gate

import (
	"context"
	"io"
	"log/slog"
	"os"
	"reflect"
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
)

// integrationNativeIDs is Gate's own contract name for each symbol, which
// differs from the unified one (BTC_USDT, not BTCUSDT).
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "BTC_USDT",
	"ETH/USDT:USDT": "ETH_USDT",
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
// contract size, fees present, and native id matching Gate's own contract name.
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
		// Evidence for #29 (contract sizes) and #31: Gate's contract size is
		// not 1, and its public maker fee is a rebate.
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
// domain.FundingRate for BTC/USDT:USDT and ETH/USDT:USDT: known interval, next
// funding time in the future, rate within a sanity bound. It makes the call the
// way the adapter does, for every contract: no row that reports an interval
// (funding_interval, in seconds) may lose it in mapping, and the rows left
// unknown are logged; the baseline had none on Gate.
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
	bySymbol := make(map[string]ccxt.FundingRate, len(rates.FundingRates))
	mappedAll := make([]domain.FundingRate, 0, len(rates.FundingRates))
	for _, fr := range rates.FundingRates {
		if fr.Symbol == nil {
			continue
		}
		bySymbol[*fr.Symbol] = fr
		mappedAll = append(mappedAll, mapFundingRate(fr, now))
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("FetchFundingRates: %d rows, interval known=%d unknown=%d %v", len(mappedAll), known, unknown, unknownSymbols)
	dropped := venuetest.DroppedIntervals(bySymbol,
		func(raw ccxt.FundingRate) string { return venuetest.InfoValue(raw, "funding_interval") },
		func(raw ccxt.FundingRate) domain.FundingRate { return mapFundingRate(raw, now) })
	if len(dropped) > 0 {
		t.Errorf("%d rows report funding_interval but map to an unknown interval: %v", len(dropped), dropped)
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

// TestIntegrationWatchTickers asserts the price stream: WatchTickers ->
// domain.Ticker for a symbol at a time, as the adapter calls it. Gate's price
// stream (futures.tickers) has a last price but no top of book; that, and the
// timestamp that dates a quote, are judged on the book stream below.
func TestIntegrationWatchTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	next := 0
	watch := func() (ccxt.Tickers, error) {
		symbol := venuetest.Symbols[next%len(venuetest.Symbols)]
		next++
		return c.api.WatchTickers(ccxt.WithWatchTickersSymbols([]string{symbol}))
	}
	obs := venuetest.Observe(ctx, venuetest.Symbols, integrationMinUpdates, watch,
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

// TestIntegrationWatchBidsAsks asserts the book stream: WatchBidsAsks ->
// domain.Ticker (bid/ask only) for a symbol at a time. Every update must carry
// an exchange timestamp and a positive, uncrossed bid/ask: the freshness of a
// Gate quote is this stream's.
func TestIntegrationWatchBidsAsks(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	next := 0
	watch := func() (ccxt.Tickers, error) {
		symbol := venuetest.Symbols[next%len(venuetest.Symbols)]
		next++
		return c.api.WatchBidsAsks(ccxt.WithWatchBidsAsksSymbols([]string{symbol}))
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
	// The unit trap: a level is in contracts, and Gate's contract is not one
	// unit of the base asset. Read as base units its book would be far too deep.
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatal(err)
	}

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
		// for.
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
		if size := c.markets.ContractSize(symbol); !size.IsPositive() || size.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: contract size = %s, want the fraction of the base asset one contract holds", symbol, size)
		}

		// A perpetual's book holds 300 levels; asking for more gets those.
		deep, err := c.FetchOrderBook(context.Background(), symbol, 1000)
		if err != nil {
			t.Fatalf("FetchOrderBook %s at 1000 levels: %v", symbol, err)
		}
		if len(deep.Bids) > 300 || len(deep.Asks) > 300 {
			t.Errorf("order book %s has %d bids and %d asks, want at most 300", symbol, len(deep.Bids), len(deep.Asks))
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
