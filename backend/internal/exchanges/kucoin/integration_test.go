//go:build integration

// Package kucoin integration tests call KuCoin Futures' real public REST and
// WebSocket endpoints (issue #242). They need network egress that reaches
// api-futures.kucoin.com and the WebSocket server its bullet-public call names,
// and are gated behind the "integration" build tag so `go test ./...` never
// dials the network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/kucoin/...
//
// There is one test per CCXT call the adapter makes (FetchContractMarkets,
// FetchTickers, WatchBidsAsks, FetchFundingRates, FetchOrderBook,
// FetchFundingRateHistory), each asserting the raw CCXT response and its mapping
// to the domain model, and one on the adapter's own merged Tickers stream. The
// raw responses are recorded under testdata/fixtures/ for the replay e2e only
// when the whole run passes and observed every file; a failing run, or one
// narrowed with -run, records nothing.
package kucoin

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
)

// integrationNativeIDs is KuCoin's own contract name for each symbol: its BTC
// is XBT.
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "XBTUSDTM",
	"ETH/USDT:USDT": "ETHUSDTM",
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
	if err := c.markets.Load(c.loadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
}

// TestIntegrationFetchMarkets asserts FetchContractMarkets -> domain.Market for
// BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual, positive contract
// size, fees present, and native id matching KuCoin's own contract name. It
// also pins the CCXT fault the adapter works around: FetchMarkets returns no
// market at all.
func TestIntegrationFetchMarkets(t *testing.T) {
	c := newIntegrationClient(t)

	raw, err := c.api.FetchContractMarkets()
	if err != nil {
		t.Fatalf("FetchContractMarkets: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("FetchContractMarkets returned no markets")
	}
	if broken, err := c.api.FetchMarkets(); err == nil && len(broken) > 0 {
		t.Logf("FetchMarkets now returns %d markets: the adapter's FetchContractMarkets workaround may no longer be needed", len(broken))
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
			t.Errorf("market %s: not present in FetchContractMarkets response (count=%d)", symbol, len(raw))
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
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s min_amount=%s min_cost=%s taker=%s maker=%s",
			symbol, ccxtutil.DerefString(rawMarket.Id), mapped.ContractSize, mapped.AmountStep, mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee)
	}
	t.Logf("FetchContractMarkets: %d markets", len(raw))

	venuetest.CheckAssetClasses(t, exchangeID, raw)
	venuetest.CheckTradingStatuses(t, exchangeID, raw)

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates ->
// domain.FundingRate for BTC/USDT:USDT and ETH/USDT:USDT: known interval, next
// funding time in the future, rate within a sanity bound. It makes the call the
// way the adapter does, for every contract: no row that reports an interval
// (currentGranularity, in milliseconds) may lose it in mapping.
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
		func(raw ccxt.FundingRate) string { return venuetest.InfoValue(raw, "currentGranularity") },
		func(raw ccxt.FundingRate) domain.FundingRate { return mapFundingRate(raw, now) })
	if len(dropped) > 0 {
		t.Errorf("%d rows report currentGranularity but map to an unknown interval: %v", len(dropped), dropped)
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
// FetchTickers -> domain.Ticker with a last price for every contract, and no
// bid or ask, which come from the book stream. Its 24 h change is not verified
// (issue #242), so none is served.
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
		mapped := mapTicker(raw, now)
		if err := venuetest.ValidatePrice(raw, mapped); err != nil {
			t.Error(err)
		}
		if mapped.Change24h.Valid {
			t.Errorf("ticker %s: change_24h is served (%s) but KuCoin's is not verified", symbol, mapped.Change24h.Decimal)
		}
		if !mapped.Volume24h.IsPositive() {
			t.Errorf("ticker %s: volume_24h is %s, want positive", symbol, mapped.Volume24h)
		}
	}

	recording.Add(t, "tickers.json", fixture)
}

// mapRawBook maps a raw book update as the adapter does.
func mapRawBook(c *Client, raw ccxt.Ticker) domain.Ticker {
	return mapBidAsk(raw, time.Now().UTC(), c.markets.ContractSize(ccxtutil.DerefString(raw.Symbol)))
}

// TestIntegrationWatchBidsAsks asserts the book stream: WatchBidsAsks ->
// domain.Ticker (bid/ask only) for a symbol at a time. Every update must carry
// an exchange timestamp, a positive, uncrossed bid/ask and sizes that are the
// venue's contracts times the contract size: the freshness of a KuCoin quote is
// this stream's.
func TestIntegrationWatchBidsAsks(t *testing.T) {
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
		return api.WatchBidsAsks(ccxt.WithWatchBidsAsksSymbols([]string{symbol}))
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
// is recent. KuCoin serves 20 or 100 levels and nothing else.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)
	// The unit trap: a level is in contracts, and KuCoin's contract is not one
	// unit of the base asset. Read as base units its book would be far too deep.
	loadMarkets(t, c)

	fixture := make(map[string]ccxt.OrderBook, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		raw, err := c.api.FetchOrderBook(symbol, ccxt.WithFetchOrderBookLimit(int64(bookDepth(venuetest.BookLevels))))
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
		if size := c.markets.ContractSize(symbol); !size.IsPositive() || size.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: contract size = %s, want the fraction of the base asset one contract holds", symbol, size)
		}

		deep, err := c.FetchOrderBook(context.Background(), symbol, 1000)
		if err != nil {
			t.Fatalf("FetchOrderBook %s at 1000 levels: %v", symbol, err)
		}
		if len(deep.Bids) > 100 || len(deep.Asks) > 100 {
			t.Errorf("order book %s has %d bids and %d asks, want at most 100", symbol, len(deep.Bids), len(deep.Asks))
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
// of eight days with none missing, and a window of more than one page (KuCoin
// returns the newest 100 rows and takes no limit) whole. An empty window is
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
		if len(rows) <= historyPage {
			t.Errorf("over 80 days: %d settlements, want more than one page of %d", len(rows), historyPage)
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
