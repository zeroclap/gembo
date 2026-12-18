package arbitrageworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// memStore is a store.Store that holds what a collector would have stored and
// records the opportunities written to it. The worker reads its snapshot from it.
type memStore struct {
	store.Store

	mu          sync.Mutex
	markets     map[string]map[string]domain.Market
	tickers     map[string]map[string]domain.Ticker
	funding     map[string]map[string]domain.FundingRate
	rows        map[string]domain.Arbitrage // by type, symbol and pair
	writes      int                         // rows stored
	removals    int                         // rows removed
	batches     int                         // calls of WriteArbitrage: one pipeline each
	events      []published                 // what was published, in order
	writeErr    error                       // fails WriteArbitrage while set
	snaps       int                         // snapshot reads: one per venue per reload
	marketReads int                         // reads of a venue\'s markets
	onList      func(exchange string)       // runs as a snapshot reads tickers, to land an update in the gap
	listErr     error
}

func newMemStore() *memStore {
	return &memStore{
		markets: map[string]map[string]domain.Market{},
		tickers: map[string]map[string]domain.Ticker{},
		funding: map[string]map[string]domain.FundingRate{},
		rows:    map[string]domain.Arbitrage{},
	}
}

func (m *memStore) setMarket(mk domain.Market) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.markets[mk.ExchangeID] == nil {
		m.markets[mk.ExchangeID] = map[string]domain.Market{}
	}
	m.markets[mk.ExchangeID][mk.Symbol] = mk
}

func (m *memStore) setTicker(t domain.Ticker) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tickers[t.ExchangeID] == nil {
		m.tickers[t.ExchangeID] = map[string]domain.Ticker{}
	}
	m.tickers[t.ExchangeID][t.Symbol] = t
}

func (m *memStore) setFunding(fr domain.FundingRate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.funding[fr.ExchangeID] == nil {
		m.funding[fr.ExchangeID] = map[string]domain.FundingRate{}
	}
	m.funding[fr.ExchangeID][fr.Symbol] = fr
}

func (m *memStore) ListMarkets(_ context.Context, exchange string) ([]domain.Market, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marketReads++
	return slices.Collect(maps.Values(m.markets[exchange])), nil
}

func (m *memStore) ListTickers(_ context.Context, exchange string) ([]domain.Ticker, error) {
	m.mu.Lock()
	err, hook := m.listErr, m.onList
	out := slices.Collect(maps.Values(m.tickers[exchange]))
	m.snaps++
	m.mu.Unlock()
	if hook != nil {
		hook(exchange) // after the read: the snapshot is already what it was
	}
	return out, err
}

func (m *memStore) ListFundingRates(_ context.Context, exchange string) ([]domain.FundingRate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.funding[exchange])), nil
}

// published is one thing sent on a pair's channel.
type published struct {
	removal bool
	key     string // the row's key
	row     domain.Arbitrage
	at      time.Time // the removal's time
}

// rowKeyOf is how the Redis store keys a row: by the pair, whichever way round it
// trades.
func rowKeyOf(arbType domain.ArbitrageType, symbol, a, b string) string {
	return string(arbType) + "|" + symbol + "|" + min(a, b) + "|" + max(a, b)
}

func (m *memStore) SetArbitrage(_ context.Context, a domain.Arbitrage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.set(a)
	return nil
}

func (m *memStore) set(a domain.Arbitrage) {
	key := rowKeyOf(a.Type, a.Symbol, a.ExchangeA, a.ExchangeB)
	m.rows[key] = a
	m.writes++
	m.events = append(m.events, published{key: key, row: a})
}

func (m *memStore) RemoveArbitrage(_ context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remove(arbType, symbol, exchangeA, exchangeB, time.Time{})
	return nil
}

func (m *memStore) remove(arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string, at time.Time) {
	key := rowKeyOf(arbType, symbol, exchangeA, exchangeB)
	delete(m.rows, key)
	m.removals++
	m.events = append(m.events, published{removal: true, key: key, at: at})
}

// WriteArbitrage stores and removes what the batch says, as one pipeline.
func (m *memStore) WriteArbitrage(_ context.Context, b store.ArbitrageBatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writeErr != nil {
		return m.writeErr
	}
	m.batches++
	for _, a := range b.Set {
		m.set(a)
	}
	for _, r := range b.Remove {
		m.remove(r.Type, r.Symbol, r.ExchangeA, r.ExchangeB, b.At)
	}
	return nil
}

func (m *memStore) removed() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removals
}

func (m *memStore) pipelines() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.batches
}

func (m *memStore) published() []published {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}

func (m *memStore) setWriteErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writeErr = err
}

func (m *memStore) ListArbitrage(_ context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return storetest.SelectArbitrage(slices.Collect(maps.Values(m.rows)), q), nil
}

func (m *memStore) written() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

func (m *memStore) marketsRead() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.marketReads
}

func (m *memStore) snapshots() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snaps
}

func (m *memStore) row(key string) (domain.Arbitrage, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.rows[key]
	return a, ok
}

func (m *memStore) all() map[string]domain.Arbitrage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.rows)
}

// clock is a time the test moves.
type clock struct {
	mu sync.Mutex
	t  time.Time
	// step is added to the time on every read, so that code that measures how
	// long it ran sees time pass.
	step time.Duration
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.t
	c.t = c.t.Add(c.step)
	return t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

const sym = "BTC/USDT:USDT"

func market(venue, symbol string) domain.Market {
	return domain.Market{
		ExchangeID: venue, Symbol: symbol, BaseAsset: strings.SplitN(symbol, "/", 2)[0], QuoteAsset: "USDT", SettleAsset: "USDT",
		MarketType: domain.MarketTypePerpetual, Active: true,
		TradingStatus: domain.TradingStatusTrading, AssetClass: domain.AssetClassCrypto,
		NativeID: strings.ReplaceAll(strings.SplitN(symbol, ":", 2)[0], "/", "") + "-" + venue,
		TakerFee: decimal.RequireFromString("0.0005"), MakerFee: decimal.RequireFromString("0.0002"),
		ContractSize: decimal.NewFromInt(1),
	}
}

func ticker(venue, symbol, bid, ask string, source time.Time) domain.Ticker {
	return domain.Ticker{
		ExchangeID: venue, Symbol: symbol,
		Price: decimal.RequireFromString(bid), Bid: decimal.RequireFromString(bid), Ask: decimal.RequireFromString(ask),
		Volume24h:  decimal.NewFromInt(1000),
		SourceTime: source, ReceivedAt: source.Add(50 * time.Millisecond), QuoteReceivedAt: source.Add(50 * time.Millisecond),
		UpdatedAt: source.Add(50 * time.Millisecond),
	}
}

func funding(venue, symbol, rate string, fetched, next time.Time) domain.FundingRate {
	return domain.FundingRate{
		ExchangeID: venue, Symbol: symbol, Rate: decimal.RequireFromString(rate),
		NextFundingTime: next, IntervalHours: 8,
		FetchedAt: fetched, UpdatedAt: fetched, SourceTime: fetched,
	}
}

func tickerMsg(t domain.Ticker) *goredis.Message {
	b, _ := json.Marshal(t)
	return &goredis.Message{Channel: rediskey.TickerPubSub(t.ExchangeID), Payload: string(b)}
}

func fundingMsg(fr domain.FundingRate) *goredis.Message {
	b, _ := json.Marshal(fr)
	return &goredis.Message{Channel: rediskey.FundingRatePubSub(fr.ExchangeID), Payload: string(b)}
}

// world is a market of venues and symbols in a store, as of a moment.
func world(st *memStore, at time.Time, venues []string, symbols ...string) {
	for v, venue := range venues {
		for i, symbol := range symbols {
			st.setMarket(market(venue, symbol))
			mid := 100 + float64(i)*10 + float64(v)*0.3
			st.setTicker(ticker(venue, symbol, fmt.Sprintf("%.2f", mid-0.05), fmt.Sprintf("%.2f", mid+0.05), at.Add(-500*time.Millisecond)))
			st.setFunding(funding(venue, symbol, fmt.Sprintf("0.000%d", 1+v+i), at.Add(-time.Second), at.Add(time.Hour)))
		}
	}
}

var quiet = slog.New(slog.DiscardHandler)

// newWorker builds a Worker on st with a clock the test owns, started at t0.
func newWorker(st *memStore, venues []string, t0 time.Time, opts ...Option) (*Worker, *clock) {
	clk := &clock{t: t0}
	calc := arbitrage.NewCalculator(st, quiet)
	spread := arbitrage.NewSpreadCalculator(st, quiet)
	w := New(nil, st, calc, spread, venues, quiet, append([]Option{withClock(clk.now), WithMinSymbolInterval(0)}, opts...)...)
	return w, clk
}

// settle recomputes everything that is dirty, as the loop would, moving the clock
// past the minimum interval between rounds. A symbol that waits only for the refresh
// interval is left, still dirty.
func settle(t *testing.T, w *Worker, clk *clock) {
	t.Helper()
	for range 1000 {
		done, next := w.computeDue(context.Background())
		if done == 0 && (next.IsZero() || len(changed(w)) == 0) {
			return // nothing is dirty, or only what waits for the refresh interval
		}
		clk.advance(w.minInterval + time.Millisecond)
	}
	t.Fatal("the worker never ran out of dirty symbols")
}

func dirtySymbols(w *Worker) []string {
	return slices.Sorted(maps.Keys(w.dirty))
}

// changed are the symbols that wait for a recompute because an input changed (or
// aged, or a reload asked for it), as opposed to those that only wait for a stored
// row to be refreshed: an update that changes no input marks the latter once a row
// of the symbol is stored, and they are not due before the refresh interval.
func changed(w *Worker) []string {
	var out []string
	for _, symbol := range dirtySymbols(w) {
		if !w.dirty[symbol].quiet {
			out = append(out, symbol)
		}
	}
	return out
}

var venues3 = []string{"bybit", "okx", "gate"}

func TestAMessageThatChangesNoInputMarksNothing(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)
	if len(w.dirty) != 0 {
		t.Fatalf("dirty after settling: %v", dirtySymbols(w))
	}

	held, _ := w.inputs.Ticker("bybit", sym)

	tests := []struct {
		name string
		msg  *goredis.Message
		want bool // marks the symbol
	}{
		{"the same quote again", tickerMsg(held), false},
		{"only the last price, the volume and the times", tickerMsg(func() domain.Ticker {
			n := held
			n.Price = n.Price.Add(decimal.NewFromInt(7))
			n.Volume24h = n.Volume24h.Add(decimal.NewFromInt(500))
			n.SourceTime = n.SourceTime.Add(time.Second)
			n.ReceivedAt = n.ReceivedAt.Add(time.Second)
			n.QuoteReceivedAt = n.QuoteReceivedAt.Add(time.Second)
			return n
		}()), false},
		{"a new bid", tickerMsg(func() domain.Ticker { n := held; n.Bid = n.Bid.Add(decimal.RequireFromString("0.01")); return n }()), true},
		{"a new ask", tickerMsg(func() domain.Ticker { n := held; n.Ask = n.Ask.Add(decimal.RequireFromString("0.01")); return n }()), true},
		{"a size at the bid", tickerMsg(func() domain.Ticker {
			n := held
			n.BidQty = decimal.NewNullDecimal(decimal.NewFromInt(3))
			return n
		}()), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w.apply(tc.msg, clk.now())
			if got := len(changed(w)) > 0; got != tc.want {
				t.Errorf("marked for a recompute = %v (%v), want %v", got, changed(w), tc.want)
			}
			// What changes no input still marks the symbol, for the refresh of the rows
			// stored of it, which waits for the refresh interval.
			if e := w.dirty[sym]; !tc.want && (e == nil || !e.quiet) {
				t.Errorf("an update that changes no input left %+v, want a mark for a refresh", e)
			}
			clear(w.dirty)
		})
	}
}

func TestAMessageThatChangesNoInputIsStillKept(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)

	// The venue's quote has the same prices with a later time: it is as fresh as
	// that, though it marks nothing.
	held, _ := w.inputs.Ticker("bybit", sym)
	later := held
	later.Price = later.Price.Add(decimal.NewFromInt(7))
	later.SourceTime = later.SourceTime.Add(400 * time.Millisecond)
	w.apply(tickerMsg(later), clk.now())

	got, _ := w.inputs.Ticker("bybit", sym)
	if !got.Price.Equal(later.Price) || !got.SourceTime.Equal(later.SourceTime) {
		t.Errorf("memory has price %s at %s, want the message's %s at %s", got.Price, got.SourceTime, later.Price, later.SourceTime)
	}
	if len(changed(w)) != 0 {
		t.Errorf("marked %v for a recompute", changed(w))
	}
}

func TestAFundingRateMarksItsSymbolOnlyWhenTheRateOrTheScheduleChanges(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)

	base := st.funding["okx"][sym]
	for name, tc := range map[string]struct {
		change func(fr *domain.FundingRate)
		want   bool
	}{
		"only a later fetch time and other prices": {func(fr *domain.FundingRate) {
			fr.FetchedAt = fr.FetchedAt.Add(time.Minute)
			fr.MarkPrice = decimal.NewFromInt(99)
			fr.IndexPrice = decimal.NewFromInt(98)
			fr.NextFundingRate = decimal.RequireFromString("0.5")
		}, false},
		"the rate":         {func(fr *domain.FundingRate) { fr.Rate = fr.Rate.Add(decimal.RequireFromString("0.0001")) }, true},
		"the interval":     {func(fr *domain.FundingRate) { fr.IntervalHours = 4 }, true},
		"the next payment": {func(fr *domain.FundingRate) { fr.NextFundingTime = fr.NextFundingTime.Add(8 * time.Hour) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			w.apply(fundingMsg(base), clk.now()) // back to what the store holds
			clear(w.dirty)
			fr := base
			tc.change(&fr)
			w.apply(fundingMsg(fr), clk.now())
			if got := len(changed(w)) > 0; got != tc.want {
				t.Errorf("marked for a recompute = %v (%v), want %v", got, changed(w), tc.want)
			}
			if got := w.dirty[sym]; tc.want && (got == nil || len(got.venues) != 1 || !got.venues.Has("okx") || got.venues.Has("bybit")) {
				t.Errorf("dirty entry = %+v, want okx alone", got)
			}
			clear(w.dirty)
		})
	}
}

func TestMessagesThatAreNotUpdatesOfAVenueAreIgnored(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)

	good := ticker("bybit", sym, "123.00", "123.10", t0)
	other := tickerMsg(ticker("bybit", sym, "123.00", "123.10", t0))
	other.Channel = rediskey.TickerPubSub("htx") // a venue the worker does not run
	wrongVenue := tickerMsg(ticker("okx", sym, "123.00", "123.10", t0))
	wrongVenue.Channel = rediskey.TickerPubSub("bybit") // its payload says another venue
	perSymbol := tickerMsg(good)
	perSymbol.Channel = rediskey.TickerSymbolPubSub("bybit", sym)

	for name, msg := range map[string]*goredis.Message{
		"another venue":               other,
		"a payload of another venue":  wrongVenue,
		"a per-symbol channel":        perSymbol,
		"a payload that is not json":  {Channel: rediskey.TickerPubSub("bybit"), Payload: "{"},
		"a ticker with no symbol":     tickerMsg(domain.Ticker{ExchangeID: "bybit"}),
		"a funding rate with no body": {Channel: rediskey.FundingRatePubSub("bybit"), Payload: "null"},
	} {
		w.apply(msg, clk.now())
		if len(w.dirty) != 0 {
			t.Errorf("%s marked %v", name, dirtySymbols(w))
		}
	}
	if held, _ := w.inputs.Ticker("bybit", sym); held.Bid.String() == "123" {
		t.Error("an ignored message changed the inputs")
	}
}

func TestTheSweepFindsInputsThatAgedWithNoMessage(t *testing.T) {
	t0 := time.Now()
	policy := domain.DefaultQualityPolicy()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)
	w.sweep(clk.now()) // takes note of the state
	if len(w.dirty) != 0 {
		t.Fatalf("a fresh world is dirty after a sweep: %v", dirtySymbols(w))
	}

	t.Run("a quote past its limit", func(t *testing.T) {
		// bybit's quote is the only one that has no message since, and it was made
		// at t0-0.5s: it passes the limit at t0+9.5s. The others are kept fresh.
		// (The refresh of a symbol's rows, at 10 s, has its own test.)
		clk.advance(policy.MaxTickerAge - time.Second)
		for _, venue := range []string{"okx", "gate"} {
			held, _ := w.inputs.Ticker(venue, sym)
			held.SourceTime = clk.now()
			w.inputs.SetTicker(held, clk.now()) // a heartbeat: the same prices, a later time
		}
		w.sweep(clk.now())
		if len(w.dirty) != 0 {
			t.Fatalf("nothing has aged yet, but %v is dirty", dirtySymbols(w))
		}
		clk.advance(600 * time.Millisecond)
		w.sweep(clk.now())
		e := w.dirty[sym]
		if e == nil || e.all || !e.venues.Has("bybit") || e.venues.Has("okx") {
			t.Fatalf("dirty entry = %+v, want %s for bybit alone", e, sym)
		}
		if !e.since.IsZero() {
			t.Errorf("an input that aged has no message to have waited from, since = %s", e.since)
		}
		clear(w.dirty)
		w.sweep(clk.now()) // reported once
		if len(w.dirty) != 0 {
			t.Errorf("an input that aged was reported again: %v", dirtySymbols(w))
		}
	})

	t.Run("a funding rate past its limit", func(t *testing.T) {
		// The rates were fetched a second before t0: this is when they are 148 s old.
		clk.advance(policy.MaxFundingAge - 3*time.Second - clk.now().Sub(t0))
		for _, venue := range venues3 {
			held, _ := w.inputs.Ticker(venue, sym)
			held.SourceTime = clk.now()
			w.inputs.SetTicker(held, clk.now()) // the quotes are kept fresh: only the rates age
		}
		w.sweep(clk.now())
		if len(w.dirty) != 0 {
			t.Fatalf("no funding rate has reached %s, but %v is dirty", policy.MaxFundingAge, dirtySymbols(w))
		}
		clk.advance(3 * time.Second)
		for _, venue := range venues3 {
			held, _ := w.inputs.Ticker(venue, sym)
			held.SourceTime = clk.now()
			w.inputs.SetTicker(held, clk.now())
		}
		w.sweep(clk.now())
		e := w.dirty[sym]
		if e == nil {
			t.Fatal("funding rates that are past 150 s mark nothing")
		}
		for _, venue := range venues3 {
			if !e.venues.Has(venue) {
				t.Errorf("%s's funding rate aged but %s was not marked for it", venue, sym)
			}
		}
	})
}

func TestAPaymentThatCameDueMarksItsSymbol(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	fr := st.funding["gate"][sym]
	fr.NextFundingTime = t0.Add(3 * time.Second)
	st.setFunding(fr)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)
	w.sweep(clk.now())
	clear(w.dirty)

	clk.advance(2 * time.Second)
	w.sweep(clk.now())
	if len(w.dirty) != 0 {
		t.Fatalf("the payment is not due yet, but %v is dirty", dirtySymbols(w))
	}
	clk.advance(2 * time.Second)
	w.sweep(clk.now())
	if e := w.dirty[sym]; e == nil || !e.venues.Has("gate") {
		t.Fatalf("dirty entry = %+v, want %s for gate", e, sym)
	}
	clear(w.dirty)
	clk.advance(time.Second)
	w.sweep(clk.now())
	if len(w.dirty) != 0 {
		t.Errorf("a payment that came due was reported again: %v", dirtySymbols(w))
	}
}

func TestAnUpdateCostsTheOpportunitiesOfThePairsItTouches(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)
	if got, want := st.written(), 3*2; got != want {
		t.Fatalf("the first recompute wrote %d rows, want %d (3 pairs, 2 strategies)", got, want)
	}

	before := st.written()
	held, _ := w.inputs.Ticker("okx", sym)
	held.Bid = held.Bid.Add(decimal.RequireFromString("0.02"))
	w.apply(tickerMsg(held), clk.now())
	settle(t, w, clk)

	// okx is in two of the three pairs: each has a funding and a spread row.
	if got, want := st.written()-before, 2*2; got != want {
		t.Errorf("an okx update wrote %d rows, want %d (the pairs of okx, 2 strategies)", got, want)
	}
	for _, a := range st.all() {
		if a.ExchangeA == "bybit" && a.ExchangeB == "gate" {
			continue
		}
		if a.Type == domain.ArbitrageTypeSpread && (a.ExchangeA == "okx" || a.ExchangeB == "okx") {
			var bid decimal.Decimal
			if a.Spread.BuyExchangeID == "okx" {
				bid = a.Spread.BuyBid
			} else {
				bid = a.Spread.SellBid
			}
			if !bid.Equal(held.Bid) {
				t.Errorf("%s %s-%s has okx's bid %s, want the update's %s", a.Type, a.ExchangeA, a.ExchangeB, bid, held.Bid)
			}
		}
	}
}

func TestStartLosesNoUpdateBetweenTheSubscribeAndTheSnapshot(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	events := make(chan any, 16)

	// The update lands after the snapshot of okx's tickers was read: the snapshot
	// has the old quote, the buffer has the new one.
	newer := ticker("okx", sym, "150.00", "150.10", t0)
	var once sync.Once
	st.onList = func(exchange string) {
		if exchange == "okx" {
			once.Do(func() { events <- tickerMsg(newer) })
		}
	}
	w, _ := newWorker(st, venues3, t0)
	w.clock = time.Now // a loop on a moving clock
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.loop(ctx, events, nil) }()
	defer stopped(t, cancel, done)

	waitFor(t, "an opportunity built on the update that came in the gap", func() bool {
		for _, a := range st.all() {
			if a.Type == domain.ArbitrageTypeSpread && a.Spread != nil &&
				(a.Spread.BuyAsk.Equal(newer.Ask) || a.Spread.SellBid.Equal(newer.Bid)) {
				return true
			}
		}
		return false
	})
}

func TestADroppedSubscriptionLeadsToAFullReload(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym, "ETH/USDT:USDT")
	events := make(chan any, 16)
	w, _ := newWorker(st, venues3, t0)
	w.clock = time.Now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.loop(ctx, events, nil) }()
	defer stopped(t, cancel, done)

	waitFor(t, "the first recompute", func() bool { return st.written() == 2*3*2 })
	snaps, written := st.snapshots(), st.written()
	if snaps != len(venues3) {
		t.Fatalf("the start read %d snapshots, want one per venue (%d)", snaps, len(venues3))
	}

	// What was published while the connection was down is lost: okx has a new
	// quote that no message carried.
	missed := ticker("okx", sym, "150.00", "150.10", time.Now())
	st.setTicker(missed)
	time.Sleep(50 * time.Millisecond)
	if st.snapshots() != snaps {
		t.Fatal("the worker reloaded with nothing to say it should")
	}

	// A single confirmation is not the connection made again: a reconnection
	// confirms every pattern.
	events <- &goredis.Subscription{Kind: "psubscribe", Channel: patterns[0], Count: 1}
	time.Sleep(50 * time.Millisecond)
	if st.snapshots() != snaps {
		t.Fatal("the worker reloaded on half a reconnection")
	}
	events <- &goredis.Subscription{Kind: "psubscribe", Channel: patterns[1], Count: 2}

	waitFor(t, "a full reload", func() bool { return st.snapshots() == 2*snaps })
	// Every symbol is recomputed from it, and what it stores is what changed: the
	// two pairs of okx's symbol that carry the quote, in both strategies. ETH's
	// rows are the same as they were.
	waitFor(t, "every symbol recomputed from it", func() bool { return st.written() >= written+2*2 })
	time.Sleep(50 * time.Millisecond)
	if got := st.written() - written; got != 2*2 {
		t.Errorf("the reload stored %d rows, want only the 4 that changed", got)
	}
	got := false
	for _, a := range st.all() {
		if a.Symbol == sym && a.Spread != nil && (a.Spread.BuyAsk.Equal(missed.Ask) || a.Spread.SellBid.Equal(missed.Bid)) {
			got = true
		}
	}
	if !got {
		t.Error("no opportunity carries the quote that was lost while the connection was down")
	}
}

func TestAReloadMakesWhatTheStoreHoldsTheOnlyInputs(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)

	// A flush: what the store held is gone, and what a collector writes next is
	// what it has now.
	st.mu.Lock()
	st.tickers = map[string]map[string]domain.Ticker{}
	st.funding = map[string]map[string]domain.FundingRate{}
	st.mu.Unlock()
	st.setTicker(ticker("bybit", "ETH/USDT:USDT", "10.00", "10.10", t0))
	st.setMarket(market("bybit", "ETH/USDT:USDT"))

	w.reload(context.Background())
	if _, ok := w.inputs.Ticker("okx", sym); ok {
		t.Error("a ticker the store no longer holds is still in memory")
	}
	if _, ok := w.inputs.Ticker("bybit", "ETH/USDT:USDT"); !ok {
		t.Error("a ticker the store holds was not read")
	}
	// Both are recomputed: the one the store holds, and the one it no longer does,
	// whose stored rows the worker has to remove.
	if got := dirtySymbols(w); !slices.Equal(got, []string{sym, "ETH/USDT:USDT"}) {
		t.Errorf("dirty after the reload = %v, want the symbol the store holds and the one it lost", got)
	}
	settle(t, w, clk)
	if rows := st.all(); len(rows) != 0 {
		t.Errorf("rows of a symbol the store no longer holds are still stored: %v", slices.Sorted(maps.Keys(rows)))
	}
	if got := st.removed(); got != 3*2 {
		t.Errorf("%d rows were removed, want the 6 of %s", got, sym)
	}
}

func TestAReloadThatCannotReadKeepsWhatIsInMemoryAndTriesAgain(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)

	st.mu.Lock()
	st.listErr = errors.New("redis is down")
	st.mu.Unlock()
	w.reload(context.Background())
	if _, ok := w.inputs.Ticker("okx", sym); !ok {
		t.Fatal("a failed reload emptied the inputs")
	}
	if w.retryAt.IsZero() || w.retryAt.Sub(clk.now()) > reloadRetry {
		t.Errorf("retryAt = %s, want a retry within %s", w.retryAt, reloadRetry)
	}
	if w.reloadDue() {
		t.Error("the retry is due at once")
	}
	clk.advance(reloadRetry + time.Second)
	if !w.reloadDue() {
		t.Error("the retry is not due after the wait")
	}
}

// Nothing announces a market. A worker that starts before the collector has
// stored any reads none, and would make no pair until its next reload: an update
// for a contract it has no market of is how it finds out.
func TestAMarketStoredAfterTheSnapshotIsReadWhenAnUpdateAsksForIt(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	stored := st.markets
	st.markets = map[string]map[string]domain.Market{} // the collector has stored none yet
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)
	if st.written() != 0 {
		t.Fatalf("%d rows were written with no market of any contract", st.written())
	}

	// The collector stores the markets, then the quotes of every venue keep coming.
	st.markets = stored
	for _, venue := range venues3 {
		held, _ := w.inputs.Ticker(venue, sym)
		held.Bid = held.Bid.Add(decimal.RequireFromString("0.01"))
		w.apply(tickerMsg(held), clk.now())
	}
	if len(w.wantMarkets) != len(venues3) || w.marketsDue() {
		t.Fatalf("want every venue's markets asked for, but not before %s since they were last read (asked %v, due %v)", marketsEvery, w.wantMarkets, w.marketsDue())
	}
	settle(t, w, clk)
	if st.written() != 0 {
		t.Fatal("a row was written before the markets were read")
	}

	clk.advance(marketsEvery)
	if !w.marketsDue() {
		t.Fatal("the markets are not due after the wait")
	}
	w.readMarkets(context.Background())
	settle(t, w, clk)
	if st.written() == 0 {
		t.Fatal("no opportunity was made once the markets were read")
	}
	if _, ok := st.row("spread|" + sym + "|bybit|okx"); !ok {
		t.Errorf("no opportunity for bybit and okx among %v", slices.Sorted(maps.Keys(st.all())))
	}
	if len(w.wantMarkets) != 0 {
		t.Errorf("still asking for %v after reading them", w.wantMarkets)
	}
}

// A contract that has no market even after they were read is not asked for again
// until the next reload: it would keep the worker reading every venue's markets.
func TestAContractWithNoMarketAsksOnlyOnce(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(context.Background())
	settle(t, w, clk)
	reads := st.marketsRead()

	orphan := ticker("okx", "ORPHAN/USDT:USDT", "1.00", "1.10", t0)
	for i := range 20 {
		orphan.Bid = orphan.Bid.Add(decimal.RequireFromString("0.001"))
		w.apply(tickerMsg(orphan), clk.now())
		clk.advance(marketsEvery)
		if w.marketsDue() {
			w.readMarkets(context.Background())
		}
		_ = i
	}
	if got := st.marketsRead() - reads; got != 1 {
		t.Errorf("20 updates of a contract with no market made %d reads of the markets, want 1", got)
	}

	w.reload(context.Background()) // markets are read afresh, and the contract may ask again
	w.apply(tickerMsg(orphan), clk.now())
	if !w.wantMarkets["okx"] {
		t.Error("after a reload the contract cannot ask again")
	}
}

func TestMinSymbolIntervalHoldsUnderABurst(t *testing.T) {
	t0 := time.Now()
	const interval = 100 * time.Millisecond
	st := newMemStore()
	world(st, t0, venues3, sym, "ETH/USDT:USDT")
	w, clk := newWorker(st, venues3, t0, WithMinSymbolInterval(interval))
	w.reload(context.Background())
	settle(t, w, clk)
	clk.advance(time.Second)

	bump := func(symbol string, n int) {
		held, _ := w.inputs.Ticker("okx", symbol)
		held.Bid = held.Bid.Add(decimal.NewFromInt(int64(n)).Mul(decimal.RequireFromString("0.00001")))
		w.apply(tickerMsg(held), clk.now())
	}

	// The first change of BTC is recomputed at once.
	before := st.written()
	bump(sym, 1)
	if done, _ := w.computeDue(context.Background()); done != 1 {
		t.Fatalf("a change after a quiet second recomputed %d symbols, want 1", done)
	}
	perRecompute := st.written() - before
	if perRecompute == 0 {
		t.Fatal("a recompute wrote nothing")
	}

	// A burst of changes within the interval is held, and the symbol stays dirty.
	for i := 2; i <= 50; i++ {
		clk.advance(time.Millisecond)
		bump(sym, i)
		if done, next := w.computeDue(context.Background()); done != 0 {
			t.Fatalf("the burst's change %d recomputed BTC again, %d ms after the last", i, i-1)
		} else if next.IsZero() {
			t.Fatal("no time is given for the symbol that is held to come due")
		}
	}
	if !slices.Contains(dirtySymbols(w), sym) {
		t.Fatal("a held symbol is no longer dirty")
	}
	if got := st.written() - before; got != perRecompute {
		t.Fatalf("the burst wrote %d rows, want only the first recompute's %d", got, perRecompute)
	}

	// Another symbol is not held by it.
	bump("ETH/USDT:USDT", 1)
	if done, _ := w.computeDue(context.Background()); done != 1 {
		t.Fatalf("ETH was recomputed %d times while BTC was held, want once", done)
	}

	// When the interval is over the symbol is recomputed once, from the newest.
	clk.advance(interval)
	done, next := w.computeDue(context.Background())
	if done != 1 || !next.IsZero() {
		t.Fatalf("after the interval: %d recomputed, next %s, want 1 and nothing left", done, next)
	}
	var last decimal.Decimal
	for _, a := range st.all() {
		if a.Symbol == sym && a.Type == domain.ArbitrageTypeSpread && (a.ExchangeA == "okx" || a.ExchangeB == "okx") {
			if a.Spread.BuyExchangeID == "okx" {
				last = a.Spread.BuyBid
			} else {
				last = a.Spread.SellBid
			}
		}
	}
	newest, _ := w.inputs.Ticker("okx", sym)
	if !last.Equal(newest.Bid) {
		t.Errorf("the recompute used okx's bid %s, want the newest %s", last, newest.Bid)
	}
}

func TestAChangeIsRecomputedBeforeAReloadsBacklog(t *testing.T) {
	t0 := time.Now()
	st := newMemStore()
	var symbols []string
	for i := range 40 {
		symbols = append(symbols, fmt.Sprintf("C%02d/USDT:USDT", i))
	}
	world(st, t0, venues3, symbols...)
	// Every read of the clock takes 30 ms, so a pass spends its budget after a
	// symbol or two.
	w, clk := newWorker(st, venues3, t0)
	clk.step = 30 * time.Millisecond
	w.reload(context.Background())
	if len(w.dirty) != len(symbols) {
		t.Fatalf("a reload marked %d symbols, want %d", len(w.dirty), len(symbols))
	}

	held, _ := w.inputs.Ticker("okx", symbols[39])
	held.Bid = held.Bid.Add(decimal.RequireFromString("0.5"))
	w.apply(tickerMsg(held), clk.now())

	done, next := w.computeDue(context.Background())
	if done == 0 || done >= len(symbols) {
		t.Fatalf("a pass recomputed %d of %d symbols, want it to stop at its budget", done, len(symbols))
	}
	if next.IsZero() {
		t.Error("the rest is due, but the pass says nothing is")
	}
	if _, waiting := w.dirty[symbols[39]]; waiting {
		t.Errorf("the changed symbol waited behind a reload's backlog (%d of %d done)", done, len(symbols))
	}
	if !w.last[symbols[39]].After(time.Time{}) {
		t.Error("the changed symbol was not the one recomputed")
	}
}

// stopped ends a worker that runs in a goroutine and says if it ended any way but
// by being stopped.
func stopped(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("the worker ended with %v, want it stopped", err)
	}
}

// waitFor polls until cond holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The rows the worker has written after a run of random updates are the rows a
// full recompute of the same final state gives (issue #249): the incremental path
// and the full one are the same code.
//
// Until a symbol is recomputed again, a row may lag in what is not an input of the
// opportunity and so marks nothing: the last price, the volumes, the mark and
// index prices, when a rate was fetched. So the run is compared twice: first with
// those left out, which is what the incremental path must have right at every
// moment, then, after a reload has recomputed every symbol, as it is.
//
// Nothing here may depend on how fast the machine is. The last seed starts its
// world late, as a machine that took half a minute to get to the full recompute
// would, so that a comparison that reads the real clock fails on every run and not
// only on a slow runner.
func TestIncrementalRowsEqualAFullRecompute(t *testing.T) {
	for _, c := range []struct {
		seed int64
		late time.Duration // how far the real clock is ahead of the world's, by the end
	}{{1, 0}, {2, 0}, {3, 30 * time.Second}} {
		t.Run(fmt.Sprintf("seed=%d", c.seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(c.seed))
			ctx := context.Background()
			venues := []string{"bybit", "okx", "gate", "binance"}
			var symbols []string
			for i := range 9 {
				symbols = append(symbols, fmt.Sprintf("C%d/USDT:USDT", i))
			}
			t0 := time.Now().Add(-c.late)
			held := newMemStore() // what the collectors have stored
			world(held, t0, venues, symbols...)

			// The worker starts from a snapshot of a store that already holds the
			// world, and has its own to write to.
			inc := newMemStore()
			inc.markets, inc.tickers, inc.funding = held.markets, held.tickers, held.funding
			w, clk := newWorker(inc, venues, t0)
			w.reload(ctx)
			settle(t, w, clk)

			price := map[[2]string]float64{}
			for _, v := range venues {
				for i, s := range symbols {
					price[[2]string{v, s}] = 100 + float64(i)*10
				}
			}
			for step := range 1500 {
				venue, symbol := venues[rng.Intn(len(venues))], symbols[rng.Intn(len(symbols))]
				key := [2]string{venue, symbol}
				switch op := rng.Intn(10); {
				case op < 5: // the quote moves
					move := float64(1+rng.Intn(10)) * 0.01
					if rng.Intn(2) == 0 {
						move = -move
					}
					price[key] += move
					mid := price[key]
					tk := ticker(venue, symbol, fmt.Sprintf("%.2f", mid-0.05), fmt.Sprintf("%.2f", mid+0.05), t0.Add(-time.Duration(rng.Intn(3000))*time.Millisecond))
					if rng.Intn(3) == 0 {
						tk.BidQty = decimal.NewNullDecimal(decimal.NewFromInt(int64(1 + rng.Intn(5))))
						tk.AskQty = decimal.NewNullDecimal(decimal.NewFromInt(int64(1 + rng.Intn(5))))
					}
					held.setTicker(tk)
					w.apply(tickerMsg(tk), clk.now())
				case op < 7: // nothing but the last price and the volume change
					tk := held.tickers[venue][symbol]
					tk.Price = tk.Price.Add(decimal.NewFromInt(1))
					tk.Volume24h = tk.Volume24h.Add(decimal.NewFromInt(10))
					held.setTicker(tk)
					w.apply(tickerMsg(tk), clk.now())
				case op < 9: // the funding rate or its schedule changes
					fr := held.funding[venue][symbol]
					fr.Rate = decimal.NewFromFloat(float64(rng.Intn(30)) * 0.00001)
					if rng.Intn(4) == 0 {
						fr.IntervalHours = []int{1, 4, 8}[rng.Intn(3)]
					}
					if rng.Intn(4) == 0 {
						fr.NextFundingTime = t0.Add(time.Duration(1+rng.Intn(8)) * time.Hour)
					}
					held.setFunding(fr)
					w.apply(fundingMsg(fr), clk.now())
				default: // a fetch of the same funding rate
					fr := held.funding[venue][symbol]
					fr.FetchedAt = fr.FetchedAt.Add(time.Millisecond)
					fr.MarkPrice = fr.MarkPrice.Add(decimal.NewFromInt(1))
					held.setFunding(fr)
					w.apply(fundingMsg(fr), clk.now())
				}
				if step%7 == 0 {
					settle(t, w, clk)
				}
			}
			settle(t, w, clk)

			// A full recompute of the same final state, by the entry point that
			// reads a store. That entry point reads the real clock, and everything
			// above ran on the test's own, so on a slow machine (the race detector
			// under CI's load took seven seconds a seed) the quotes age only for the
			// full recompute and it finds them stale, with the 10 s of the default
			// policy. Its policy lets a quote be as old as the test could ever run.
			// Staleness itself is the business of the tests of Inputs.Aged.
			anyAge := domain.DefaultQualityPolicy()
			anyAge.MaxTickerAge, anyAge.MaxFundingAge = time.Hour, time.Hour
			full := newMemStore()
			full.markets, full.tickers, full.funding = held.markets, held.tickers, held.funding
			if err := arbitrage.NewCalculator(full, quiet, arbitrage.WithQualityPolicy(anyAge)).Recompute(ctx, venues); err != nil {
				t.Fatal(err)
			}
			if err := arbitrage.NewSpreadCalculator(full, quiet, arbitrage.WithQualityPolicy(anyAge)).Recompute(ctx, venues); err != nil {
				t.Fatal(err)
			}
			if len(full.all()) == 0 {
				t.Fatal("the full recompute made no opportunities: the test checks nothing")
			}

			sameRows(t, "after the updates, apart from what marks nothing", normalized(inc.all(), true), normalized(full.all(), true))

			w.reload(ctx)
			settle(t, w, clk)
			sameRows(t, "after a reload", normalized(inc.all(), false), normalized(full.all(), false))
		})
	}
}

func sameRows(t *testing.T, when string, got, want map[string]string) {
	t.Helper()
	for key, w := range want {
		g, ok := got[key]
		if !ok {
			t.Errorf("%s: %s: a full recompute has it, the incremental run does not", when, key)
			continue
		}
		if g != w {
			t.Errorf("%s: %s differs:\n incremental %s\n full        %s", when, key, g, w)
		}
	}
	for key := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("%s: %s: the incremental run has it, a full recompute does not", when, key)
		}
	}
}

// normalized is each row as JSON with what a recompute changes without the terms
// changing left out: when it ran, and the seconds to the next payment. With
// displayOnly it also leaves out what an opportunity shows and is not worked out
// from: the legs' last prices and volumes, the mark and index prices, the
// predicted rate and when a rate was fetched.
func normalized(rows map[string]domain.Arbitrage, displayOnly bool) map[string]string {
	out := make(map[string]string, len(rows))
	for key, a := range rows {
		a.UpdatedAt = time.Time{}
		if f := a.Funding; f != nil {
			c := *f
			c.NextPayment.TimeUntilSecs = 0
			if displayOnly {
				for _, leg := range []*domain.ArbitrageLeg{&c.Long, &c.Short} {
					leg.Price, leg.Volume24h = decimal.Zero, decimal.Zero
					leg.MarkPrice, leg.IndexPrice, leg.NextFundingRate = decimal.Zero, decimal.Zero, decimal.Zero
					leg.FundingFetchedAt = time.Time{}
				}
			}
			a.Funding = &c
		}
		if s := a.Spread; s != nil && displayOnly {
			c := *s
			c.BuyVolume24h, c.SellVolume24h = decimal.Zero, decimal.Zero
			a.Spread = &c
		}
		if displayOnly {
			a.Version = "" // a hash of what is left out as well
		}
		b, _ := json.Marshal(a)
		out[key] = string(b)
	}
	return out
}
