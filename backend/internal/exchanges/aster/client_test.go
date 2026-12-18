package aster

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	btc = "BTC/USDT:USDT"
	eth = "ETH/USDT:USDT"
)

// perp is a perpetual as Aster's exchangeInfo lists it (the fields CCXT and the
// rules read, as seen on 2026-12-18).
func perp(symbol, status, contractType string, symbolType int, tags ...string) map[string]any {
	if tags == nil {
		tags = []string{}
	}
	base := symbol[:len(symbol)-4]
	return map[string]any{
		"symbol": symbol, "pair": symbol, "status": status, "contractType": contractType,
		"baseAsset": base, "quoteAsset": "USDT", "marginAsset": "USDT",
		"pricePrecision": 1, "quantityPrecision": 3,
		"underlyingType": "COIN", "underlyingSubType": tags, "symbolType": symbolType,
		"filters": []any{
			map[string]any{"filterType": "PRICE_FILTER", "tickSize": "0.1", "minPrice": "0.1", "maxPrice": "1000000"},
			map[string]any{"filterType": "LOT_SIZE", "stepSize": "0.001", "minQty": "0.001", "maxQty": "1000"},
			map[string]any{"filterType": "MIN_NOTIONAL", "notional": "5"},
		},
	}
}

// exchangeInfoClient is a client of a fake Aster whose exchangeInfo lists the
// given perpetuals and a spot BTC/USDT market, which CCXT reads in the same call.
func exchangeInfoClient(t *testing.T, perps ...map[string]any) *Client {
	t.Helper()
	spot := map[string]any{
		"symbol": "BTCUSDT", "status": "TRADING", "baseAsset": "BTC", "quoteAsset": "USDT",
		"pricePrecision": 2, "quantityPrecision": 5,
		"filters": []any{map[string]any{"filterType": "LOT_SIZE", "stepSize": "0.00001", "minQty": "0.00001"}},
	}
	v := privatetest.New(t)
	v.Reply("GET sapi.asterdex.com/api/v3/exchangeInfo", 200, privatetest.Encode(t, map[string]any{"symbols": []any{spot}}))
	v.Reply("GET fapi.asterdex.com/fapi/v3/exchangeInfo", 200, privatetest.Encode(t, map[string]any{"symbols": perps}))
	c := New(discardLogger())
	v.Install(c.api)
	return c
}

// Markets lists the perpetuals CCXT reads, with the class and state the rules
// give them, and leaves out the spot market that comes in the same call and a
// contract that states no type yet (PENDING_TRADING): CCXT reads it as spot.
func TestMarketsListsPerpetualsOnly(t *testing.T) {
	c := exchangeInfoClient(t,
		perp("BTCUSDT", "TRADING", "PERPETUAL", 0, "Top"),
		perp("NVDAUSDT", "TRADING", "PERPETUAL", 1, "STOCK"),
		perp("OPENAIUSDT", "TRADING", "PERPETUAL", 1, "pre-launch", "STOCK"),
		perp("TONUSDT", "SETTLING", "PERPETUAL", 0, "Top"),
		perp("NEWUSDT", "PENDING_TRADING", "", 0),
	)

	markets, err := c.Markets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.Market{}
	for _, m := range markets {
		if m.MarketType != domain.MarketTypePerpetual {
			t.Errorf("%s is a %s market, want perpetuals only", m.Symbol, m.MarketType)
		}
		got[m.NativeID] = m
	}
	if len(got) != 4 {
		t.Fatalf("listed %d markets %v, want the 4 perpetuals: no spot BTC/USDT and no pending contract", len(markets), got)
	}
	for id, want := range map[string]struct {
		status domain.TradingStatus
		class  domain.AssetClass
	}{
		"BTCUSDT":    {domain.TradingStatusTrading, domain.AssetClassCrypto},
		"NVDAUSDT":   {domain.TradingStatusTrading, domain.AssetClassTradFi},
		"OPENAIUSDT": {domain.TradingStatusPreMarket, domain.AssetClassTradFi},
		"TONUSDT":    {domain.TradingStatusNotTrading, domain.AssetClassCrypto},
	} {
		m := got[id]
		if m.TradingStatus != want.status || m.AssetClass != want.class {
			t.Errorf("%s: status %s class %s, want %s and %s", id, m.TradingStatus, m.AssetClass, want.status, want.class)
		}
		if m.SettleAsset != "USDT" || !m.ContractSize.Equal(decimal.NewFromInt(1)) {
			t.Errorf("%s: settle %q contract size %s, want USDT and 1", id, m.SettleAsset, m.ContractSize)
		}
	}
	if got["TONUSDT"].NativeStatus != "SETTLING" {
		t.Errorf("TONUSDT native status = %q, want the venue's own", got["TONUSDT"].NativeStatus)
	}
}

// A failed read is an error, never an empty list that would clear the markets.
func TestMarketsFailureIsAnError(t *testing.T) {
	v := privatetest.New(t)
	v.Reply("GET sapi.asterdex.com/api/v3/exchangeInfo", 200, `{"symbols":[]}`)
	v.Reply("GET fapi.asterdex.com/fapi/v3/exchangeInfo", 502, `bad gateway`)
	c := New(discardLogger())
	v.Install(c.api)
	if markets, err := c.Markets(context.Background()); err == nil {
		t.Errorf("Markets = %v, nil; want an error", markets)
	}
}

// fakeFunding answers the two funding calls the adapter makes.
type fakeFunding struct {
	rates         map[string]ccxt.FundingRate
	intervalErrs  []error
	intervalCalls int
}

func (f *fakeFunding) FetchFundingRates(...ccxt.FetchFundingRatesOptions) (ccxt.FundingRates, error) {
	return ccxt.FundingRates{FundingRates: f.rates}, nil
}

func (f *fakeFunding) FetchFundingIntervals(...ccxt.FetchFundingIntervalsOptions) (ccxt.FundingRates, error) {
	f.intervalCalls++
	if len(f.intervalErrs) > 0 {
		err := f.intervalErrs[0]
		f.intervalErrs = f.intervalErrs[1:]
		return ccxt.FundingRates{}, err
	}
	return ccxt.FundingRates{FundingRates: map[string]ccxt.FundingRate{
		btc: {Symbol: new(btc), Interval: new("8h")},
		eth: {Symbol: new(eth), Interval: new("4h")},
	}}, nil
}

// premiumRow is a row of Aster's premium index as CCXT parses it: the rate and
// the next settlement, and no interval and no FundingTimestamp (checked against
// CCXT 4.5.92: of 771 rows none had an interval, and BTC's FundingTimestamp was
// null with NextFundingTimestamp set).
func premiumRow(symbol string, rate float64, next int64) ccxt.FundingRate {
	return ccxt.FundingRate{
		Symbol: new(symbol), FundingRate: new(rate), NextFundingTimestamp: new(float64(next)),
		MarkPrice: new(45182.76), IndexPrice: new(45204.51), Timestamp: new(next - 1000),
	}
}

func pollOnce(t *testing.T, c *Client) []domain.FundingRate {
	t.Helper()
	ch := make(chan domain.FundingRate, 16)
	c.pollFundingRates(context.Background(), ch)
	close(ch)
	var got []domain.FundingRate
	for fr := range ch {
		got = append(got, fr)
	}
	return got
}

// A row carries the interval fundingInfo reports for it and the time of its next
// settlement, which CCXT keeps in another field than Binance's parser does.
// Aster's funding list holds ids that are no market (SHIELD*, and ids in
// Chinese); CCXT leaves them as their own id, and none of them is emitted.
func TestPollFundingRatesCarriesIntervalAndPaymentTime(t *testing.T) {
	const next = int64(1_797_638_400_000)
	c := &Client{logger: discardLogger(), funding: &fakeFunding{rates: map[string]ccxt.FundingRate{
		btc:             premiumRow(btc, 0.00006859, next),
		eth:             premiumRow(eth, -0.0001, next),
		"雪球USDT":        premiumRow("雪球USDT", 0.0001, next),
		"SHIELDADAUSDT": premiumRow("SHIELDADAUSDT", 0.0001, next),
	}}}

	got := map[string]domain.FundingRate{}
	for _, fr := range pollOnce(t, c) {
		got[fr.Symbol] = fr
	}
	if len(got) != 2 {
		t.Fatalf("emitted %d rows %v, want only BTC and ETH: the others are no market", len(got), got)
	}
	for symbol, hours := range map[string]int{btc: 8, eth: 4} {
		fr := got[symbol]
		if fr.IntervalHours != hours {
			t.Errorf("%s interval = %d h, want %d h as fundingInfo says", symbol, fr.IntervalHours, hours)
		}
		if want := time.UnixMilli(next).UTC(); !fr.NextFundingTime.Equal(want) {
			t.Errorf("%s next funding time = %s, want %s", symbol, fr.NextFundingTime, want)
		}
		if fr.ExchangeID != exchangeID {
			t.Errorf("%s exchange = %q", symbol, fr.ExchangeID)
		}
	}
	if !got[btc].Rate.Equal(decimal.RequireFromString("0.00006859")) || !got[eth].Rate.Equal(decimal.RequireFromString("-0.0001")) {
		t.Errorf("rates = %s and %s", got[btc].Rate, got[eth].Rate)
	}
}

// A symbol whose interval fundingInfo does not give stays unknown: nothing
// assumes 8 h.
func TestPollFundingRatesNeverGuessesAnInterval(t *testing.T) {
	c := &Client{logger: discardLogger(), funding: &fakeFunding{rates: map[string]ccxt.FundingRate{
		"NEW/USDT:USDT": premiumRow("NEW/USDT:USDT", 0.0001, 1_797_638_400_000),
	}}}
	got := pollOnce(t, c)
	if len(got) != 1 || got[0].IntervalHours != 0 {
		t.Errorf("emitted %+v, want one row with an unknown interval", got)
	}
}

func TestPollFundingRatesIntervalErrors(t *testing.T) {
	transient := &ccxt.Error{Type: "NetworkError"}
	fatal := &ccxt.Error{Type: "BadRequest"}

	tests := []struct {
		name      string
		errs      []error
		wantCalls int
		wantHours int
	}{
		{name: "no error", wantCalls: 1, wantHours: 8},
		{name: "transient errors are retried", errs: []error{transient, transient}, wantCalls: 3, wantHours: 8},
		{name: "fatal error leaves the interval unknown", errs: []error{fatal}, wantCalls: 1, wantHours: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &fakeFunding{intervalErrs: tt.errs, rates: map[string]ccxt.FundingRate{btc: premiumRow(btc, 0.0001, 1_797_638_400_000)}}
				c := &Client{funding: fake, logger: discardLogger()}

				got := pollOnce(t, c)
				// One row per poll: nothing is emitted for a retried attempt.
				if len(got) != 1 || got[0].IntervalHours != tt.wantHours {
					t.Fatalf("emitted %+v, want one row with IntervalHours %d", got, tt.wantHours)
				}
				if fake.intervalCalls != tt.wantCalls {
					t.Errorf("FetchFundingIntervals calls = %d, want %d", fake.intervalCalls, tt.wantCalls)
				}
			})
		})
	}
}

// ---- the merge of prices and books

func price(symbol string, last, volume, change float64) ccxt.Ticker {
	return ccxt.Ticker{Symbol: new(symbol), Last: new(last), BaseVolume: new(volume), Percentage: new(change), Timestamp: new(int64(1_797_609_171_250))}
}

func book(symbol string, bid, ask float64, at int64) bookUpdate {
	return bookUpdate{
		book: ccxt.Ticker{Symbol: new(symbol), Bid: new(bid), Ask: new(ask), BidVolume: new(2.5), AskVolume: new(3.5), Timestamp: new(at)},
		at:   time.UnixMilli(at + 150),
	}
}

func loadedClient(t *testing.T) *Client {
	t.Helper()
	c := New(discardLogger())
	err := c.markets.Load(func(...any) (map[string]ccxt.MarketInterface, error) {
		return map[string]ccxt.MarketInterface{
			btc: {Id: new("BTCUSDT"), ContractSize: new(1.0)},
			eth: {Id: new("ETHUSDT"), ContractSize: new(1.0)},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Nothing is published for a contract until its book has arrived, a price is
// merged into the quote it has, a book into the price, and the quote's time stays
// the book's whatever the price list says.
func TestMergeWaitsForABookAndKeepsTheQuoteTime(t *testing.T) {
	c := loadedClient(t)
	priceCh := make(chan ccxt.Tickers)
	bookCh := make(chan []bookUpdate)
	out := make(chan domain.Ticker, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.mergeTickerStreams(ctx, []string{btc}, priceCh, bookCh, out)
	}()

	// A price first: not a quote. ETH was not asked for.
	priceCh <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{btc: price(btc, 45017.4, 13856.2, -0.968), eth: price(eth, 1466.7, 500, 0.945)}}
	// A book: now one, with the price in it.
	bookCh <- []bookUpdate{book(btc, 45017.7, 45022.9, 1_000), book(eth, 1466.0, 1466.1, 1_000)}
	first := <-out
	if first.Symbol != btc || first.Bid.String() != "45017.7" || first.Ask.String() != "45022.9" {
		t.Fatalf("first ticker = %s %s/%s, want BTC's book", first.Symbol, first.Bid, first.Ask)
	}
	if first.Price.String() != "45017.4" || first.Volume24h.String() != "13856.2" {
		t.Errorf("price %s volume %s, want the price list's", first.Price, first.Volume24h)
	}
	// Verified: served as the venue states it.
	if !first.Change24h.Valid || first.Change24h.Decimal.String() != "-0.968" {
		t.Errorf("change_24h = %v, want -0.968", first.Change24h)
	}
	if !first.BidQty.Valid || first.BidQty.Decimal.String() != "2.5" || first.AskQty.Decimal.String() != "3.5" {
		t.Errorf("sizes = %v/%v, want 2.5/3.5 base units", first.BidQty, first.AskQty)
	}
	if want := time.UnixMilli(1_000); !first.SourceTime.Equal(want) {
		t.Errorf("source time = %s, want the book's %s", first.SourceTime, want)
	}

	// A price after: the quote and its time are the book's.
	priceCh <- ccxt.Tickers{Tickers: map[string]ccxt.Ticker{btc: price(btc, 45020.0, 13900, -0.9)}}
	second := <-out
	if second.Price.String() != "45020" || second.Bid.String() != "45017.7" || !second.SourceTime.Equal(first.SourceTime) {
		t.Errorf("after a price: price %s bid %s time %s, want the new price on the old quote", second.Price, second.Bid, second.SourceTime)
	}
	if !second.QuoteReceivedAt.Equal(first.QuoteReceivedAt) {
		t.Errorf("a price moved the quote's receive time from %s to %s", first.QuoteReceivedAt, second.QuoteReceivedAt)
	}

	// A new book: the quote moves, the price stays.
	bookCh <- []bookUpdate{book(btc, 45030.0, 45030.1, 2_000)}
	third := <-out
	if third.Bid.String() != "45030" || third.Price.String() != "45020" || !third.SourceTime.Equal(time.UnixMilli(2_000)) {
		t.Errorf("after a book: bid %s price %s time %s", third.Bid, third.Price, third.SourceTime)
	}

	close(priceCh)
	close(bookCh)
	<-done
	select {
	case extra := <-out:
		t.Errorf("an unexpected ticker %s, ETH was not asked for", extra.Symbol)
	default:
	}
}

// ---- the adapter as the collector uses it

type fakePrices struct {
	mu      sync.Mutex
	calls   int
	tickers ccxt.Tickers
	err     error
}

func (f *fakePrices) FetchTickers(...ccxt.FetchTickersOptions) (ccxt.Tickers, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.tickers, f.err
}

func (f *fakePrices) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// quickClient is a client of a fake book stream and a fake price list.
func quickClient(t *testing.T, f *fakeAster, prices *fakePrices) *Client {
	t.Helper()
	c := loadedClient(t)
	c.bookURL = f.url()
	c.prices = prices
	c.tickersPollInterval = 10 * time.Millisecond
	c.wsTiming = wsfeed.Timing{Reconnect: 10 * time.Millisecond, ReconnectMax: 20 * time.Millisecond}
	return c
}

func next(t *testing.T, ch <-chan domain.Ticker, what string) domain.Ticker {
	t.Helper()
	select {
	case tk, ok := <-ch:
		if !ok {
			t.Fatalf("%s: the channel closed", what)
		}
		return tk
	case <-time.After(10 * time.Second):
		t.Fatalf("after 10 s: %s", what)
	}
	return domain.Ticker{}
}

// The whole path: a price list that is polled and a book that is streamed
// become one ticker, a book moves the quote, and the connection the venue drops
// is replaced by a new one that carries on.
func TestTickersMergesTheStreamAndRecoversFromADroppedConnection(t *testing.T) {
	f := newFakeAster(t)
	prices := &fakePrices{tickers: ccxt.Tickers{Tickers: map[string]ccxt.Ticker{btc: price(btc, 45017.4, 13856.2, -0.968)}}}
	c := quickClient(t, f, prices)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc, eth})
	if err != nil {
		t.Fatal(err)
	}

	eventually(t, "the connection", func() bool { return f.dial(0) != nil && len(f.dial(0).streams()) == 1 })
	eventually(t, "the first price poll", func() bool { return prices.callCount() > 0 })
	if err := f.dial(0).send(frame("BTCUSDT", 1, 5_000, "45017.7", "45022.9")); err != nil {
		t.Fatal(err)
	}
	tk := next(t, ch, "the first ticker")
	if tk.Symbol != btc || tk.Bid.String() != "45017.7" || tk.Price.String() != "45017.4" {
		t.Fatalf("first ticker = %s bid %s price %s", tk.Symbol, tk.Bid, tk.Price)
	}
	if !tk.SourceTime.Equal(time.UnixMilli(5_000)) {
		t.Errorf("source time = %s, want the book's", tk.SourceTime)
	}

	// The venue drops the connection: another is dialled, and asks for the same.
	f.dial(0).drop()
	eventually(t, "a second connection", func() bool { return f.dialCount() >= 2 && f.dial(1) != nil && len(f.dial(1).streams()) == 1 })
	if got := f.dial(1).streams(); len(got[0]) != 1 || got[0][0] != "!bookTicker" {
		t.Errorf("the new connection asked for %v", got)
	}
	if err := f.dial(1).send(frame("BTCUSDT", 2, 6_000, "45030.0", "45030.1")); err != nil {
		t.Fatal(err)
	}
	for {
		tk = next(t, ch, "a ticker from the second connection")
		if tk.Bid.String() == "45030" {
			break
		}
	}
	if tk.Price.String() != "45017.4" {
		t.Errorf("price after the reconnect = %s, want the polled one", tk.Price)
	}

	cancel()
	for range ch {
	}
}

// A failed poll is skipped and the next one is tried; the quote stream goes on.
func TestTickersSurvivesAFailedPricePoll(t *testing.T) {
	f := newFakeAster(t)
	prices := &fakePrices{err: errors.New("network down")}
	c := quickClient(t, f, prices)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the connection", func() bool { return f.dial(0) != nil })
	eventually(t, "two failed polls", func() bool { return prices.callCount() >= 2 })

	prices.mu.Lock()
	prices.err = nil
	prices.tickers = ccxt.Tickers{Tickers: map[string]ccxt.Ticker{btc: price(btc, 45017.4, 13856.2, -0.968)}}
	prices.mu.Unlock()
	if err := f.dial(0).send(frame("BTCUSDT", 1, 5_000, "45017.7", "45022.9")); err != nil {
		t.Fatal(err)
	}
	for {
		tk := next(t, ch, "a ticker once the polls recover")
		if tk.Price.IsPositive() {
			break
		}
	}
	cancel()
	for range ch {
	}
}

func TestTickersNeedsSymbols(t *testing.T) {
	if _, err := New(discardLogger()).Tickers(context.Background(), nil); err == nil {
		t.Error("Tickers with no symbols: no error")
	}
}
