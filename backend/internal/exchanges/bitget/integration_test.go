//go:build integration

// Package bitget integration tests call Bitget's real public REST and WebSocket
// endpoints (issue #247). They need network egress that reaches api.bitget.com
// and ws.bitget.com, and are gated behind the "integration" build tag so
// `go test ./...` never dials the network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/bitget/...
//
// There is one test per CCXT call the adapter makes
// (PublicMixGetV2MixMarketContracts with ParseMarket,
// PublicUtaGetV3MarketIndexComponents, WatchTicker, FetchFundingRates,
// FetchOrderBook, FetchFundingRateHistory), each asserting
// the raw CCXT response and its mapping to the domain model, and one on the
// adapter's own Tickers stream over every contract. The raw responses are
// recorded under testdata/fixtures/ for the replay e2e only when the whole run
// passes and observed every file; a failing run, or one narrowed with -run,
// records nothing.
package bitget

import (
	"context"
	"fmt"
	"maps"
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
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

const (
	integrationWindow     = 30 * time.Second
	integrationMinUpdates = 3
	// allWindow is longer: the connections of every contract are dialled
	// connStagger apart and subscribe subscribeGap apart.
	allWindow              = 60 * time.Second
	integrationMinCoverage = 0.9
)

// integrationNativeIDs is Bitget's own contract name for each symbol.
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "BTCUSDT",
	"ETH/USDT:USDT": "ETHUSDT",
}

// recording is this venue's replay fixtures. TestMain writes it only if the
// whole run passes and observed every file.
var recording = venuetest.NewRecorder("markets.json", "tickers.json", "funding_rates.json", "funding_history.json", "order_book.json")

func TestMain(m *testing.M) { os.Exit(venuetest.RunAndRecord(m, recording)) }

func newIntegrationClient(t *testing.T) *Client {
	t.Helper()
	return New(discardLogger())
}

// loadMarkets loads the markets as the adapter does before it reads quotes: it
// reads the contract size of each from them.
func loadMarkets(t *testing.T, c *Client) {
	t.Helper()
	if err := c.markets.Load(c.loadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
}

// logContractFields prints the venue's fields of a contract, with the values of
// those that take few, for whoever looks for a pre-market marker.
func logContractFields(t *testing.T, raw []ccxt.MarketInterface) {
	t.Helper()
	values := map[string]map[string]int{}
	var rwa []string
	for _, m := range raw {
		info, _ := m.Info.(map[string]any)
		for key, v := range info {
			if values[key] == nil {
				values[key] = map[string]int{}
			}
			values[key][fmt.Sprint(v)]++
		}
		if ccxtutil.AssetClassOf(exchangeID, m) == domain.AssetClassTradFi {
			rwa = append(rwa, ccxtutil.DerefString(m.Id))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if len(values[key]) <= 12 {
			t.Logf("contract field %s: %v", key, values[key])
		} else {
			t.Logf("contract field %s: %d values", key, len(values[key]))
		}
	}
	slices.Sort(rwa)
	t.Logf("TradFi contracts (%d): %v", len(rwa), rwa)
}

// TestIntegrationIndexComponents asserts the index components call, which is what
// tells a pre-market contract: BTC and ETH have sources outside Bitget.
func TestIntegrationIndexComponents(t *testing.T) {
	c := newIntegrationClient(t)
	for _, symbol := range venuetest.Symbols {
		exchanges, err := c.readIndex(0, integrationNativeIDs[symbol])
		if err != nil {
			t.Fatalf("index components %s: %v", symbol, err)
		}
		t.Logf("index of %s: %v", symbol, exchanges)
		if len(exchanges) < 2 {
			t.Errorf("index of %s has %v, want several sources", symbol, exchanges)
		}
	}
	if _, err := c.readIndex(0, "NOSUCHUSDT"); err == nil {
		t.Error("index components of an unknown contract: no error")
	}
}

// TestIntegrationFetchContracts asserts the contract list -> domain.Market for
// BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual of one unit of the
// base asset, fees and limits present, and native id matching Bitget's own. It
// reads the index sources of every contract as Run does, about a minute and a
// half.
func TestIntegrationFetchContracts(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	raw, err := fetchContracts(c.api)
	if err != nil {
		t.Fatalf("fetch contracts: %v", err)
	}
	// A contract whose read failed (a 429, say) is queued again by the next
	// annotate, as the next markets read does in the collector.
	pace := pacer.New(1, indexEvery)
	for attempt := 1; ; attempt++ {
		c.index.annotate(raw, time.Now())
		failed, err := c.index.readQueued(ctx, pace, c.readIndex)
		if failed == 0 && ctx.Err() == nil {
			break
		}
		t.Logf("attempt %d: index sources of %d contracts not read: %v", attempt, failed, err)
		if attempt == 3 || ctx.Err() != nil {
			t.Fatalf("index sources not read: %v %v", err, ctx.Err())
		}
	}
	c.index.annotate(raw, time.Now())
	var preMarket []string
	for _, m := range raw {
		if mapMarket(m, time.Now()).TradingStatus == domain.TradingStatusPreMarket {
			preMarket = append(preMarket, ccxtutil.DerefString(m.Id))
		}
	}
	slices.Sort(preMarket)
	t.Logf("pre-market (no index source outside Bitget): %d %v", len(preMarket), preMarket)
	// A handful of contracts have none; many would mean the sources changed.
	if len(preMarket) > len(raw)/20 {
		t.Errorf("%d of %d contracts read as pre-market", len(preMarket), len(raw))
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
			t.Errorf("market %s: not present in the contract list (count=%d)", symbol, len(raw))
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
		t.Logf("market %s: id=%s contract_size=%s amount_step=%s (CCXT's %v) min_amount=%s min_cost=%s taker=%s maker=%s",
			symbol, ccxtutil.DerefString(rawMarket.Id), mapped.ContractSize, mapped.AmountStep,
			ccxtutil.FloatToDecimal(rawMarket.Precision.Amount), mapped.MinAmount, mapped.MinCost, mapped.TakerFee, mapped.MakerFee)
	}
	t.Logf("contract list: %d USDT perpetuals", len(raw))

	// Every contract needs a step, or no order of it can be sized.
	var noStep []string
	for _, m := range raw {
		if mapMarket(m, now).AmountStep.IsZero() {
			noStep = append(noStep, ccxtutil.DerefString(m.Id))
		}
	}
	if len(noStep) > 0 {
		t.Errorf("%d contracts have no amount step: %v", len(noStep), noStep)
	}

	logContractFields(t, raw)
	venuetest.CheckAssetClasses(t, exchangeID, raw)
	venuetest.CheckTradingStatuses(t, exchangeID, raw)

	recording.Add(t, "markets.json", fixture)
}

// TestIntegrationFetchFundingRates asserts FetchFundingRates on the current
// funding rate call -> domain.FundingRate for BTC/USDT:USDT and ETH/USDT:USDT:
// known interval, next funding time in the future, rate within a sanity bound.
// No row that states an interval may lose it in mapping.
func TestIntegrationFetchFundingRates(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	rates, err := c.fetchFundingRates()
	if err != nil {
		t.Fatalf("FetchFundingRates: %v", err)
	}
	if len(rates.FundingRates) == 0 {
		t.Fatal("FetchFundingRates returned no funding rates")
	}

	now := time.Now().UTC()
	bySymbol := make(map[string]ccxt.FundingRate, len(rates.FundingRates))
	mappedAll := make([]domain.FundingRate, 0, len(rates.FundingRates))
	intervals := map[int]int{}
	for _, fr := range rates.FundingRates {
		if fr.Symbol == nil {
			continue
		}
		bySymbol[*fr.Symbol] = fr
		mapped := mapFundingRate(fr, now)
		mappedAll = append(mappedAll, mapped)
		intervals[mapped.IntervalHours]++
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("FetchFundingRates: %d rows, interval known=%d unknown=%d %v, hours: %v", len(mappedAll), known, unknown, unknownSymbols, intervals)
	dropped := venuetest.DroppedIntervals(bySymbol,
		func(raw ccxt.FundingRate) string { return venuetest.InfoValue(raw, "fundingRateInterval") },
		func(raw ccxt.FundingRate) domain.FundingRate { return mapFundingRate(raw, now) })
	if len(dropped) > 0 {
		t.Errorf("%d rows report fundingRateInterval but map to an unknown interval: %v", len(dropped), dropped)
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

// TestIntegrationWatchTicker asserts the ticker channel: WatchTicker ->
// domain.Ticker. Every update must carry an exchange timestamp, a last price, a
// positive, uncrossed bid/ask, sizes that are units of the base asset, and the
// venue's rolling 24 h change.
func TestIntegrationWatchTicker(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	t.Cleanup(func() { wsfeed.Discard(&api.BaseExchange) })
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	mapRaw := func(raw ccxt.Ticker) domain.Ticker {
		return mapTicker(raw, time.Now().UTC(), c.markets.ContractSize(ccxtutil.DerefString(raw.Symbol)))
	}
	next := 0
	watch := func() (ccxt.Tickers, error) {
		symbol := venuetest.Symbols[next%len(venuetest.Symbols)]
		next++
		ticker, err := api.WatchTicker(symbol)
		if err != nil {
			return ccxt.Tickers{}, err
		}
		return ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: ticker}}, nil
	}
	obs := venuetest.Observe(ctx, venuetest.Symbols, integrationMinUpdates, watch,
		func(raw ccxt.Ticker) (string, error) {
			mapped := mapRaw(raw)
			if err := venuetest.CheckTopOfBookSizes(exchangeID, raw, mapped, c.markets.ContractSize(mapped.Symbol)); err != nil {
				return mapped.Symbol, err
			}
			if err := venuetest.CheckChange24h(exchangeID, raw, mapped); err != nil {
				return mapped.Symbol, err
			}
			return mapped.Symbol, venuetest.ValidateTicker(raw, mapped)
		})

	for _, err := range obs.Invalid {
		t.Errorf("ticker update: %v", err)
	}
	for _, msg := range obs.Shortfalls("ticker", venuetest.Symbols, integrationMinUpdates, integrationWindow) {
		t.Error(msg)
	}

	recording.Add(t, "tickers.json", obs.First)
}

// TestIntegrationTickers asserts the adapter's stream over every contract,
// which is what the collector subscribes: most deliver, BTC and ETH among them,
// and BTC's quote moves within a second (issue #253).
func TestIntegrationTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), allWindow)
	defer cancel()

	markets, err := c.Markets(ctx)
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	// As the collector does: every contract, whatever its status, which is not
	// known here (the index sources are not read).
	var symbols []string
	for _, m := range markets {
		if m.TradingStatus != domain.TradingStatusNotTrading {
			symbols = append(symbols, m.Symbol)
		}
	}
	if len(symbols) <= shardSize {
		t.Fatalf("only %d trading contracts: too few to need a second connection", len(symbols))
	}
	// BTC first, so that its connection is up for the whole window.
	slices.SortStableFunc(symbols, func(a, b string) int {
		switch {
		case a == venuetest.CadenceSymbol:
			return -1
		case b == venuetest.CadenceSymbol:
			return 1
		}
		return 0
	})

	ch, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	seen := make(map[string]bool, len(symbols))
	sized := make(map[string]bool, len(venuetest.Symbols))
	var cadence []domain.Ticker
	for tk := range ch {
		seen[tk.Symbol] = true
		if tk.Symbol == venuetest.CadenceSymbol {
			cadence = append(cadence, tk)
		}
		if slices.Contains(venuetest.Symbols, tk.Symbol) && !sized[tk.Symbol] {
			sized[tk.Symbol] = true
			if err := venuetest.CheckTopOfBookValue(tk); err != nil {
				t.Errorf("adapter ticker: %v", err)
			}
		}
	}

	var silent []string
	for _, s := range symbols {
		if !seen[s] {
			silent = append(silent, s)
		}
	}
	t.Logf("Tickers: %d of %d contracts delivered a ticker; silent: %v", len(seen), len(symbols), silent)
	for _, s := range venuetest.Symbols {
		if !seen[s] {
			t.Errorf("ticker %s: nothing delivered in %s", s, allWindow)
		}
	}
	if coverage := float64(len(seen)) / float64(len(symbols)); coverage < integrationMinCoverage {
		t.Errorf("tickers cover %.1f%% of contracts, want at least %.0f%%", 100*coverage, 100*integrationMinCoverage)
	}
	t.Logf("quote cadence %s", venuetest.MeasureQuoteCadence(cadence, venuetest.CadenceSymbol))
	if err := venuetest.CheckQuoteCadence(exchangeID, venuetest.CadenceSymbol, cadence); err != nil {
		t.Error(err)
	}
}

// TestIntegrationFetchOrderBook asserts the order book call depth at size is
// worked out from (issue #175): both sides hold levels, best price first, the
// best bid is below the best ask, and the book carries the venue's time, which
// is recent. Every depth Bitget serves is asked for.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)

	fixture := make(map[string]ccxt.OrderBook, len(venuetest.Symbols))
	for _, symbol := range venuetest.Symbols {
		raw, err := c.api.FetchOrderBook(symbol, bookOptions(venuetest.BookLevels)...)
		if err != nil {
			t.Fatalf("FetchOrderBook %s: %v", symbol, err)
		}
		now := time.Now().UTC()
		if err := venuetest.ValidateOrderBook(base.MapOrderBook(raw, symbol, now), symbol, now); err != nil {
			t.Error(err)
		}
		raw.Bids, raw.Asks = raw.Bids[:min(len(raw.Bids), venuetest.BookLevels)], raw.Asks[:min(len(raw.Asks), venuetest.BookLevels)]
		fixture[symbol] = raw

		// The top alone, which ValidateOrderBook takes for too thin a book.
		top, err := c.FetchOrderBook(context.Background(), symbol, 1)
		if err != nil {
			t.Fatalf("FetchOrderBook %s at 1 level: %v", symbol, err)
		}
		if len(top.Bids) != 1 || len(top.Asks) != 1 || !top.Bids[0].Price.LessThan(top.Asks[0].Price) {
			t.Errorf("order book %s at 1 level: %v / %v", symbol, top.Bids, top.Asks)
		}
		for _, levels := range []int{5, 15, 50, 100} {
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
			if levels == 100 && len(ob.Bids) <= venuetest.BookLevels {
				t.Errorf(`order book %s at "max" has %d bids, want more than %d`, symbol, len(ob.Bids), venuetest.BookLevels)
			}
		}
		if size := c.markets.ContractSize(symbol); !size.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: contract size = %s, want 1: the levels are read as units of the base asset", symbol, size)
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
		tail := rows[max(len(rows)-len(whole), 0):]
		for i := range min(len(tail), len(whole)) {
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

		read, err := c.historyRows(ctx, symbol, w)
		if err != nil {
			t.Fatal(err)
		}
		// The call takes no span, so its pages reach further back than the
		// window: only the window's rows are recorded.
		for _, row := range read {
			if row.Timestamp != nil && *row.Timestamp >= w.SinceMs && *row.Timestamp <= w.UntilMs {
				fixture[symbol] = append(fixture[symbol], row)
			}
		}
	}

	if _, err := c.FundingSettlements(ctx, "NOSUCH/USDT:USDT", since, runStarted); err == nil {
		t.Error("funding history of an unknown symbol: no error")
	}

	recording.Add(t, "funding_history.json", fixture)
}
