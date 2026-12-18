//go:build integration

// Package okx integration tests call OKX's real public REST/WebSocket
// endpoints (issue #28). They need network egress that reaches www.okx.com and
// ws.okx.com directly, including WebSocket upgrades, and are gated behind the
// "integration" build tag so `go test ./...` never dials the network. Run with:
//
//	go test -tags integration -count=1 -v ./internal/exchanges/okx/...
//
// There is one test per CCXT call the adapter makes for public data
// (FetchMarkets, FetchFundingRates, FetchOrderBook, WatchTickers), each
// asserting the raw CCXT response and its mapping to the domain model, and one
// on the adapter's own Tickers stream for every contract, which needs more
// than one connection. One more sends a signed request with a made-up key.
// OKX's ticker channel carries the whole quote, so it is a one-stream venue,
// like Bybit. The raw responses are recorded under testdata/fixtures/ for the
// replay e2e (issue #7) only when the whole run passes and observed every
// file; a failing run, or one narrowed with -run, records nothing.
package okx

import (
	"context"
	"io"
	"log/slog"
	"os"
	"reflect"
	"slices"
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
	// integrationMinCoverage is the share of subscribed contracts that must
	// deliver a ticker in the window. OKX sends a snapshot on subscribe, so
	// only a contract suspended mid-run should be silent.
	integrationMinCoverage = 0.99
)

// integrationNativeIDs is OKX's own instrument id for each symbol.
var integrationNativeIDs = map[string]string{
	"BTC/USDT:USDT": "BTC-USDT-SWAP",
	"ETH/USDT:USDT": "ETH-USDT-SWAP",
}

// recording is this venue's replay fixtures. TestMain writes it only if the
// whole run passes and observed every file.
var recording = venuetest.NewRecorder("markets.json", "tickers.json", "funding_rates.json", "funding_history.json", "order_book.json")

func TestMain(m *testing.M) { os.Exit(venuetest.RunAndRecord(m, recording)) }

func newIntegrationClient(t *testing.T) *Client {
	t.Helper()
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { c.api.Close() })
	return c
}

// TestIntegrationSignedRequest sends the adapter's balance read to OKX with a
// made-up key (issue #72). OKX reads the timestamp before it looks the key up:
// "API key doesn't exist" (50119) says it could read ours, and one it cannot
// read answers 50112. No account is involved.
func TestIntegrationSignedRequest(t *testing.T) {
	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAPIKey("00000000-0000-0000-0000-000000000000"),
		WithSecret("00000000000000000000000000000000"),
		WithPassphrase("made-up"))
	t.Cleanup(func() { c.api.Close() })

	_, err := c.FetchBalance(context.Background())
	if err == nil || !strings.Contains(err.Error(), `"code":"50119"`) {
		t.Fatalf("FetchBalance with a made-up key: %v, want OKX code 50119", err)
	}
}

// TestIntegrationFetchMarkets asserts FetchMarkets -> domain.Market for
// BTC/USDT:USDT and ETH/USDT:USDT: present, linear perpetual, positive
// contract size, fees present, and native id matching OKX's own instrument id.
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
		// Evidence for #29: OKX's contract size is not 1.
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
// way the adapter does, for every contract. OKX sends no interval field: CCXT
// takes fundingTime to nextFundingTime of the row. No row with both may end up
// unknown, and the rows left unknown are logged with their raw values.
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
	unmapped := map[string]int{} // raw interval values that map to "unknown"
	for _, fr := range rates.FundingRates {
		if fr.Symbol == nil {
			continue
		}
		bySymbol[*fr.Symbol] = fr
		mapped := mapFundingRate(fr, now)
		if mapped.IntervalHours == 0 {
			unmapped[ccxtutil.DerefString(fr.Interval)]++
		}
		mappedAll = append(mappedAll, mapped)
	}
	known, unknown, unknownSymbols := venuetest.IntervalCoverage(mappedAll)
	t.Logf("FetchFundingRates: %d rows, interval known=%d unknown=%d raw=%v %v",
		len(mappedAll), known, unknown, unmapped, unknownSymbols)
	dropped := venuetest.DroppedIntervals(bySymbol,
		func(raw ccxt.FundingRate) string {
			from, to := venuetest.InfoValue(raw, "fundingTime"), venuetest.InfoValue(raw, "nextFundingTime")
			if from == "" || to == "" {
				return ""
			}
			return from + " to " + to
		},
		func(raw ccxt.FundingRate) domain.FundingRate { return mapFundingRate(raw, now) })
	if len(dropped) > 0 {
		t.Errorf("%d rows report their funding times but map to an unknown interval: %v", len(dropped), dropped)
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

// loadMarkets loads the markets as the adapter does before it watches: it reads
// the contract size of each from them.
func loadMarkets(t *testing.T, c *Client) {
	t.Helper()
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatalf("load markets: %v", err)
	}
}

// mapRaw maps a raw ticker as the adapter does.
func mapRaw(c *Client, raw ccxt.Ticker) domain.Ticker {
	return mapTicker(raw, time.Now().UTC(), c.markets.ContractSize(ccxtutil.DerefString(raw.Symbol)))
}

// TestIntegrationWatchTickers asserts WatchTickers -> domain.Ticker for a
// symbol at a time, as the adapter calls it: within a bounded window, at least
// integrationMinUpdates updates per symbol, each with an exchange timestamp, a
// positive last price and a positive, uncrossed quote.
func TestIntegrationWatchTickers(t *testing.T) {
	c := newIntegrationClient(t)
	loadMarkets(t, c)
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
			mapped := mapRaw(c, raw)
			if err := venuetest.CheckTopOfBookSizes(exchangeID, raw, mapped, c.markets.ContractSize(mapped.Symbol)); err != nil {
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
	for _, raw := range obs.First {
		if err := venuetest.CheckChange24h(exchangeID, raw, mapRaw(c, raw)); err != nil {
			t.Error(err)
		}
	}

	recording.Add(t, "tickers.json", obs.First)
}

// TestIntegrationTickers asserts that the adapter's Tickers stream covers every
// active USDT perpetual, as the collector subscribes them. OKX allows 480
// subscribe requests per connection per hour and there are more contracts than
// that, so a single connection can never pass this.
func TestIntegrationTickers(t *testing.T) {
	c := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), integrationWindow)
	defer cancel()

	markets, err := c.Markets(ctx)
	if err != nil {
		t.Fatalf("Markets: %v", err)
	}
	markets = domain.FilterMarkets(markets, domain.MarketFilter{
		QuoteAssets:  []string{"USDT"},
		SettleAssets: []string{"USDT"},
		MarketTypes:  []domain.MarketType{domain.MarketTypePerpetual},
	})
	var symbols []string
	for _, m := range markets {
		if m.Active {
			symbols = append(symbols, m.Symbol)
		}
	}
	if len(symbols) <= maxSymbolsPerConn {
		t.Fatalf("only %d active USDT perpetuals: too few to need a second connection", len(symbols))
	}

	ch, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatalf("Tickers: %v", err)
	}
	seen := make(map[string]bool, len(symbols))
	sized := make(map[string]bool, len(venuetest.Symbols))
	// The whole window is read, not only until every contract has spoken: the
	// quote cadence of BTC is measured over all of it (issue #253). The channel
	// closes when the window ends.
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
			t.Errorf("ticker %s: nothing delivered in %s", s, integrationWindow)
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
// worked out from (issues #74, #175): both sides hold levels, best price first,
// the best bid is below the best ask, and the book carries the venue's time,
// which is recent.
func TestIntegrationFetchOrderBook(t *testing.T) {
	c := newIntegrationClient(t)
	// The unit trap: a level is in contracts, and OKX's contract is not one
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
