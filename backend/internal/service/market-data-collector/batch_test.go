package marketdatacollector

// The collector keeps the newest update of each symbol and writes what has
// gathered in one pipeline (issue #248). These tests run the real loops against a
// store whose writes they hold and release, so that what waits behind a write in
// flight is exactly what the test sent.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/hook"
	"github.com/zeroclap/gembo/internal/store"
)

// heldStore is a store whose batch writes wait for the test. Each write is
// recorded when it starts; it then waits for gate to be closed (a nil gate does
// not wait) and returns what fail says for its number, counted from 1.
type heldStore struct {
	store.Store

	mu      sync.Mutex
	tickers [][]domain.Ticker
	rates   [][]domain.FundingRate
	started chan struct{} // a token for each write that has started
	gate    chan struct{}
	fail    func(call int) error
}

func newHeldStore() *heldStore {
	return &heldStore{started: make(chan struct{}, 1<<16), gate: make(chan struct{})}
}

func (s *heldStore) release() { close(s.gate) }

func (s *heldStore) hold(ctx context.Context, call int) error {
	s.started <- struct{}{}
	select {
	case <-s.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.fail != nil {
		return s.fail(call)
	}
	return nil
}

func (s *heldStore) SetTickers(ctx context.Context, ts []domain.Ticker) error {
	s.mu.Lock()
	s.tickers = append(s.tickers, slices.Clone(ts))
	call := len(s.tickers)
	s.mu.Unlock()
	return s.hold(ctx, call)
}

func (s *heldStore) SetFundingRates(ctx context.Context, rs []domain.FundingRate) error {
	s.mu.Lock()
	s.rates = append(s.rates, slices.Clone(rs))
	call := len(s.rates)
	s.mu.Unlock()
	return s.hold(ctx, call)
}

// waitStarted waits until n writes have started.
func (s *heldStore) waitStarted(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-s.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the collector did not start a write")
		}
	}
}

func (s *heldStore) tickerBatches() [][]domain.Ticker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tickers)
}

func (s *heldStore) rateBatches() [][]domain.FundingRate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rates)
}

// bids is what each ticker of symbol was stored with, in the order of the writes.
func bids(batches [][]domain.Ticker, symbol string) []string {
	var out []string
	for _, b := range batches {
		for _, t := range b {
			if t.Symbol == symbol {
				out = append(out, t.Bid.String())
			}
		}
	}
	return out
}

func quote(symbol string, n int) domain.Ticker {
	now := time.Now()
	return domain.Ticker{
		ExchangeID: "okx", Symbol: symbol,
		Price: decimal.NewFromInt(int64(n)), Bid: decimal.NewFromInt(int64(n)), Ask: decimal.NewFromInt(int64(n + 1)),
		UpdatedAt: now, SourceTime: now.Add(-20 * time.Millisecond), ReceivedAt: now, QuoteReceivedAt: now,
	}
}

func rate(symbol string, n int) domain.FundingRate {
	now := time.Now()
	return domain.FundingRate{
		ExchangeID: "okx", Symbol: symbol, Rate: decimal.New(int64(n), -4),
		NextFundingTime: now.Add(time.Hour), IntervalHours: 8, UpdatedAt: now, FetchedAt: now,
	}
}

// syncBuffer is a log buffer that tests and goroutines can share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// recordingEmitter keeps the events the collector emits.
type recordingEmitter struct {
	mu     sync.Mutex
	events []hook.Event
}

func (e *recordingEmitter) Emit(_ context.Context, ev hook.Event) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, ev)
	return nil
}

func (e *recordingEmitter) symbols(typ hook.EventType) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, ev := range e.events {
		if ev.Type == typ {
			out = append(out, ev.Symbol)
		}
	}
	return out
}

// run is a collector running one venue's tickers and funding rates, with the
// venue's streams in the hands of the test. The streams do not buffer: a send
// returns when the collector has taken the update off it, so that a test knows
// the collector's reader has seen everything it sent.
type run struct {
	t       *testing.T
	c       *Collector
	venue   *streamVenue
	log     *syncBuffer
	emitter *recordingEmitter
	cancel  context.CancelFunc
	tickers chan error
	rates   chan error
}

func startRun(t *testing.T, st store.Store) *run {
	t.Helper()
	r := &run{
		t: t, log: &syncBuffer{}, emitter: &recordingEmitter{},
		venue: &streamVenue{id: "okx", tickers: make(chan domain.Ticker), rates: make(chan domain.FundingRate)},
	}
	logger := slog.New(slog.NewJSONHandler(r.log, nil))
	r.c = New(nil, st, nil, r.emitter, logger, domain.MarketFilter{}, WithLatencyLog(time.Hour))

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	t.Cleanup(cancel)
	r.tickers, r.rates = make(chan error, 1), make(chan error, 1)
	go func() { r.tickers <- r.c.subscribeToTickers(ctx, r.venue, nil) }()
	go func() { r.rates <- r.c.fundingRateLoop(ctx, r.venue, nil) }()
	return r
}

func (r *run) sendTicker(tk domain.Ticker) {
	r.t.Helper()
	select {
	case r.venue.tickers <- tk:
	case <-time.After(5 * time.Second):
		r.t.Fatalf("the collector did not take %s from the venue's stream: it is held up", tk.Symbol)
	}
}

func (r *run) sendRate(fr domain.FundingRate) {
	r.t.Helper()
	select {
	case r.venue.rates <- fr:
	case <-time.After(5 * time.Second):
		r.t.Fatalf("the collector did not take the rate of %s from the venue's stream", fr.Symbol)
	}
}

// finish closes the venue's streams and waits for the collector to store what is
// left and return.
func (r *run) finish() {
	r.t.Helper()
	close(r.venue.tickers)
	close(r.venue.rates)
	for _, ch := range []chan error{r.tickers, r.rates} {
		select {
		case err := <-ch:
			if err != nil {
				r.t.Errorf("the collector returned %v, want nil when the stream closes", err)
			}
		case <-time.After(5 * time.Second):
			r.t.Fatal("the collector did not return after the streams closed")
		}
	}
}

// superseded is what the collector counted as dropped for a newer update.
func (r *run) superseded() int {
	total := 0
	for _, c := range r.c.timings.FlushCounts() {
		if c.Stage == "superseded" && c.Scope == "okx" {
			total += c.Total
		}
	}
	return total
}

func TestABurstToOneSymbolStoresTheLastAndCountsTheRestAsSuperseded(t *testing.T) {
	st := newHeldStore()
	r := startRun(t, st)

	r.sendTicker(quote("A", 0))
	st.waitStarted(t, 1) // the writer holds A#0 and is stuck in Redis
	for i := 1; i <= 9; i++ {
		r.sendTicker(quote("A", i))
	}
	r.sendTicker(quote("B", 0)) // taken after A#9 was put away
	st.release()
	r.finish()

	batches := st.tickerBatches()
	if got, want := bids(batches, "A"), []string{"0", "9"}; !slices.Equal(got, want) {
		t.Errorf("A was stored with %v, want only the first, which was already out, and the last: %v", got, want)
	}
	if got := bids(batches, "B"); !slices.Equal(got, []string{"0"}) {
		t.Errorf("B was stored with %v", got)
	}
	// A#1 to A#8 were each replaced by the next.
	if got := r.superseded(); got != 8 {
		t.Errorf("superseded = %d, want 8", got)
	}
	// And only what was stored was announced to hooks.
	if got := r.emitter.symbols(hook.EventTickerUpdated); !slices.Equal(got[:1], []string{"A"}) || len(got) != 3 {
		t.Errorf("hook events = %v, want one for each of the 3 tickers stored", got)
	}
}

func TestEverySymbolOfABurstIsStoredAndNoneIsCountedSuperseded(t *testing.T) {
	st := newHeldStore()
	r := startRun(t, st)

	r.sendTicker(quote("S000", 0))
	st.waitStarted(t, 1)
	var want []string
	for i := 1; i <= 200; i++ {
		sym := fmt.Sprintf("S%03d", i)
		want = append(want, sym)
		r.sendTicker(quote(sym, i))
	}
	st.release()
	r.finish()

	var got []string
	for _, b := range st.tickerBatches() {
		for _, tk := range b {
			got = append(got, tk.Symbol)
		}
	}
	slices.Sort(got)
	if want = append([]string{"S000"}, want...); !slices.Equal(got, want) {
		t.Errorf("stored %d tickers, want the %d symbols sent, once each", len(got), len(want))
	}
	if got := r.superseded(); got != 0 {
		t.Errorf("superseded = %d, want 0: no symbol was updated twice", got)
	}
	// Everything that gathered behind the first write went in one pipeline.
	if batches := st.tickerBatches(); len(batches) > 3 {
		t.Errorf("%d writes for 201 tickers: the batch did not gather what waited", len(batches))
	}
}

func TestAnUpdateThatArrivesDuringAWriteIsInTheNextBatch(t *testing.T) {
	st := newHeldStore()
	r := startRun(t, st)

	r.sendTicker(quote("A", 1))
	st.waitStarted(t, 1)
	r.sendTicker(quote("B", 1))
	r.sendTicker(quote("C", 1)) // B is put away before C is taken
	st.release()
	r.finish()

	batches := st.tickerBatches()
	if len(batches) < 2 {
		t.Fatalf("%d writes, want a second one for what arrived during the first", len(batches))
	}
	if first := batches[0]; len(first) != 1 || first[0].Symbol != "A" {
		t.Errorf("the write in flight holds %+v, want only A: a later update must not join it", first)
	}
	if got := bids(batches[1:], "B"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("B was stored with %v after the first write, want it once", got)
	}
}

func TestAFailedPipelineIsLoggedAndTheLoopGoesOn(t *testing.T) {
	st := newHeldStore()
	st.release() // writes do not wait
	st.fail = func(call int) error {
		if call == 1 {
			return errors.New("connection reset by peer")
		}
		return nil
	}
	r := startRun(t, st)

	r.sendTicker(quote("A", 1))
	st.waitStarted(t, 1)
	// Its failure is logged, then the next update is stored as if nothing happened.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.log.String(), "store tickers error") {
		if time.Now().After(deadline) {
			t.Fatalf("a failed pipeline was not logged:\n%s", r.log.String())
		}
		time.Sleep(time.Millisecond)
	}
	r.sendTicker(quote("B", 2))
	st.waitStarted(t, 1)
	r.finish()

	if got := bids(st.tickerBatches(), "B"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("B was stored with %v after a failed write, want it stored", got)
	}
	logged := r.log.String()
	for _, want := range []string{`"exchange":"okx"`, `"tickers":1`, "connection reset by peer"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log lacks %s:\n%s", want, logged)
		}
	}
	// The failed batch was not announced as stored, the next was.
	if got := r.emitter.symbols(hook.EventTickerUpdated); !slices.Equal(got, []string{"B"}) {
		t.Errorf("hook events = %v, want only B", got)
	}
}

func TestABlockedRedisDoesNotBlockTheAdaptersStream(t *testing.T) {
	st := newHeldStore() // its first write never returns until the test ends
	r := startRun(t, st)
	r.sendTicker(quote("S000", 0))
	st.waitStarted(t, 1)

	// The stream does not buffer, so each send is the collector taking an update
	// while the one write in flight is stuck.
	start := time.Now()
	for i := range 20_000 {
		r.sendTicker(quote(fmt.Sprintf("S%03d", i%50), i))
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("taking 20,000 updates took %s behind a blocked write", d)
	}
	if n := len(st.tickerBatches()); n != 1 {
		t.Errorf("%d writes started while the first was stuck, want 1: a writer takes one batch at a time", n)
	}

	st.release()
	r.finish()
	// 50 symbols were waiting behind the stuck write: the rest were replaced.
	batches := st.tickerBatches()
	if len(batches) < 2 || len(batches[1]) > 50 {
		t.Errorf("batches after the release = %d writes, the second of %d tickers: want at most one of each of 50 symbols", len(batches), len(batches[len(batches)-1]))
	}
	// Each of the 20,000 sent after the first is stored or counted, never lost.
	stored := 0
	for _, b := range batches[1:] {
		stored += len(b)
	}
	if superseded := r.superseded(); superseded+stored != 20_000 {
		t.Errorf("stored %d and superseded %d, want 20,000 together", stored, superseded)
	}
}

func TestFundingRatesKeepTheLatestOfASymbolAndGoThroughOnePipeline(t *testing.T) {
	st := newHeldStore()
	r := startRun(t, st)

	r.sendRate(rate("A", 1))
	st.waitStarted(t, 1)
	r.sendRate(rate("A", 2))
	r.sendRate(rate("A", 3))
	r.sendRate(rate("B", 1))
	r.sendRate(rate("C", 1)) // B is put away before C is taken
	st.release()
	r.finish()

	batches := st.rateBatches()
	var seen []string
	for _, b := range batches {
		for _, fr := range b {
			seen = append(seen, fr.Symbol+"="+fr.Rate.String())
		}
	}
	if want := []string{"A=0.0001", "A=0.0003", "B=0.0001", "C=0.0001"}; !slices.Equal(seen, want) {
		t.Errorf("stored %v, want %v", seen, want)
	}
	if got := r.superseded(); got != 1 {
		t.Errorf("superseded = %d, want 1 (A=2 was replaced by A=3)", got)
	}
	if got := r.emitter.symbols(hook.EventFundingUpdated); len(got) != 4 {
		t.Errorf("hook events = %v, want one for each of the 4 rates stored", got)
	}
}

func TestAFailedFundingPipelineIsLoggedAndTheLoopGoesOn(t *testing.T) {
	st := newHeldStore()
	st.release()
	st.fail = func(call int) error {
		if call == 1 {
			return errors.New("EOF")
		}
		return nil
	}
	r := startRun(t, st)

	r.sendRate(rate("A", 1))
	st.waitStarted(t, 1)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.log.String(), "store funding rates error") {
		if time.Now().After(deadline) {
			t.Fatalf("a failed funding pipeline was not logged:\n%s", r.log.String())
		}
		time.Sleep(time.Millisecond)
	}
	r.sendRate(rate("B", 2))
	st.waitStarted(t, 1)
	r.finish()

	if got := len(st.rateBatches()); got != 2 {
		t.Errorf("%d funding writes, want the second after the failed first", got)
	}
}

func TestEachTickerOfABatchIsMeasuredAndTheSupersededAreStillSeenArriving(t *testing.T) {
	st := newHeldStore()
	r := startRun(t, st)

	r.sendTicker(quote("A", 0))
	st.waitStarted(t, 1)
	for i := 1; i <= 4; i++ {
		r.sendTicker(quote("A", i))
	}
	r.sendTicker(quote("B", 0))
	st.release()
	r.finish()

	counts := map[string]int{}
	for _, m := range r.c.timings.Flush() {
		counts[m.Stage] = m.Count
	}
	// One arrival for every update the venue sent, replaced or not; the queue and
	// the write for every ticker that was stored.
	if counts["exchange_to_collector"] != 6 {
		t.Errorf("exchange_to_collector has %d samples, want 6: one for each update that arrived", counts["exchange_to_collector"])
	}
	stored := 0
	for _, b := range st.tickerBatches() {
		stored += len(b)
	}
	if counts["collector_queue"] != stored || counts["redis_write"] != stored {
		t.Errorf("queue %d and write %d samples, want %d: one for each ticker stored", counts["collector_queue"], counts["redis_write"], stored)
	}
	// One backlog reading for each batch, which is how many it held.
	levels := r.c.timings.FlushLevels()
	if len(levels) != 1 || levels[0].Stage != "collector_backlog" || levels[0].Count != len(st.tickerBatches()) {
		t.Errorf("levels = %+v, want one collector_backlog reading for each write", levels)
	}
}

// marketsVenue lists the markets it is given.
type marketsVenue struct {
	*streamVenue
	markets []domain.Market
}

func (v marketsVenue) Markets(context.Context) ([]domain.Market, error) { return v.markets, nil }

// marketSink is a store that keeps the symbols of the markets stored.
type marketSink struct {
	store.Store
	symbols []string
}

func (s *marketSink) SetMarket(_ context.Context, m domain.Market) error {
	s.symbols = append(s.symbols, m.Symbol)
	return nil
}

// A venue with a filter of its own is filtered by it, and every other by the
// collector's.
func TestExchangeMarketFilterReplacesTheGlobalOne(t *testing.T) {
	market := func(symbol, asset string) domain.Market {
		return domain.Market{Symbol: symbol, QuoteAsset: asset, SettleAsset: asset, MarketType: domain.MarketTypePerpetual}
	}
	markets := []domain.Market{market("BTC/USDT:USDT", "USDT"), market("BTC/USDC:USDC", "USDC")}
	only := func(asset string) domain.MarketFilter {
		return domain.MarketFilter{QuoteAssets: []string{asset}, SettleAssets: []string{asset}}
	}

	for venue, want := range map[string]string{"okx": "BTC/USDT:USDT", "hyperliquid": "BTC/USDC:USDC"} {
		sink := &marketSink{}
		c := New(nil, sink, nil, &recordingEmitter{}, slog.New(slog.DiscardHandler), only("USDT"),
			WithExchangeMarketFilter("hyperliquid", only("USDC")))
		c.fetchAndStoreMarkets(context.Background(), marketsVenue{streamVenue: &streamVenue{id: venue}, markets: markets}, nil)
		if len(sink.symbols) != 1 || sink.symbols[0] != want {
			t.Errorf("%s: stored %v, want %s", venue, sink.symbols, want)
		}
	}
}

// lateVenue has something to learn of its contracts for its first two reads.
type lateVenue struct {
	marketsVenue
	reads *[]time.Time
}

func (v lateVenue) Markets(context.Context) ([]domain.Market, error) {
	*v.reads = append(*v.reads, time.Now())
	return v.markets, nil
}

func (v lateVenue) MarketsPending() bool { return len(*v.reads) < 3 }

func TestMarketsAreReadAgainSoonWhileAnAdapterLearnsThem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := lateVenue{marketsVenue: marketsVenue{streamVenue: &streamVenue{id: "bitget"}}, reads: new([]time.Time)}
		c := New(nil, &marketSink{}, nil, &recordingEmitter{}, slog.New(slog.DiscardHandler), domain.MarketFilter{})
		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		done := make(chan error)
		go func() { done <- c.marketLoop(ctx, v, nil) }()

		time.Sleep(2 * time.Minute)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("market loop: %v", err)
		}

		var at []time.Duration
		for _, read := range *v.reads {
			at = append(at, read.Sub(start))
		}
		want := []time.Duration{0, marketsPendingInterval, 2 * marketsPendingInterval, 2*marketsPendingInterval + marketsPollInterval}
		if !slices.Equal(at, want) {
			t.Errorf("markets read at %v, want %v", at, want)
		}
	})
}
