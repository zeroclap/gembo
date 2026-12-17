// Package arbitrageworker keeps the latest ticker and funding rate of every
// contract in memory, from the Redis Pub/Sub updates the collector publishes, and
// recomputes the opportunities of the symbols whose inputs changed (issue #249;
// README.md has the design).
package arbitrageworker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const (
	// sweepEvery is how often the worker looks for inputs that changed with time
	// alone: a quote that aged past its limit, a funding rate that did, a payment
	// that came due.
	sweepEvery = time.Second
	// snapshotEvery is how often everything is read from the store again, and every
	// symbol recomputed from it. It covers a message that was missed and a flush.
	snapshotEvery = time.Minute
	// reloadRetry is how long after a reload that could not read the store the
	// next one is tried.
	reloadRetry = 5 * time.Second
	// refreshEvery is how long a symbol's opportunities go without being written
	// before the sweep recomputes all of its pairs, whether or not an input
	// changed. A stored opportunity expires (30 s for a spread, 120 s for a
	// funding one) and a quote can be fresh for longer than that without its bid or
	// ask changing, so without this a pair would drop out of the lists while it
	// is still good. It lasts until the worker writes only what changed and
	// refreshes the rest on a schedule of its own (issue #250).
	refreshEvery = 10 * time.Second
	// marketsEvery is the least time between two reads of a venue's markets that an
	// update asked for. Nothing announces a market, so the worker reads them at a
	// reload, and when an update arrives for a contract it holds none of, which is
	// how it finds out about a contract listed after the reload, or about all of
	// them when it started before the collector had stored any.
	marketsEvery = time.Second
	// passBudget is how long a pass recomputes before it reads what has arrived.
	// The symbol it is on is finished first.
	passBudget = 50 * time.Millisecond
	// maxDrain is the most messages read between two looks at the rest of the
	// loop, so that a busy stream cannot hold up the timers.
	maxDrain = 4096
	// eventBuffer is how many messages the subscription holds while the worker is
	// busy, such as when it reads the snapshot: about 1 s of the busiest venue.
	eventBuffer = 1 << 16
)

// patterns are the Pub/Sub channels of every venue's updates. The per-symbol
// ticker channels (rediskey.TickerSymbolPubSub) end in a symbol and match neither:
// a ticker would be read twice.
var patterns = []string{"gembo:*:ticker:updates", "gembo:*:funding:updates"}

// Worker keeps the inputs of the opportunities in memory and recomputes the
// symbols that change.
type Worker struct {
	store       store.Store
	calc        *arbitrage.Calculator
	spreadCalc  *arbitrage.SpreadCalculator
	exchangeIDs []string
	redis       *goredis.Client
	logger      *slog.Logger
	timings     *Timings // nil measures nothing
	minInterval time.Duration
	clock       func() time.Time

	feeds  map[string]feed // Pub/Sub channel -> what it carries
	inputs *arbitrage.Inputs

	dirty     map[string]*dirtyEntry
	last      map[string]time.Time // when each symbol was last recomputed
	refreshed map[string]time.Time // when each symbol that has opportunities last had all its pairs recomputed

	wantMarkets map[string]bool          // venues with an update for a contract that has no market in memory
	asked       map[arbitrage.Venue]bool // contracts that have asked since the last reload
	marketsAt   time.Time                // when markets were last read

	needReload bool
	retryAt    time.Time // when a reload that failed is tried again; zero if none is waiting
	resubs     int       // subscription confirmations since the last reload
	lastBad    time.Time // when a message that could not be read was last logged
}

type feedKind int

const (
	tickerFeed feedKind = iota
	fundingFeed
)

// feed is what one Pub/Sub channel carries.
type feed struct {
	kind     feedKind
	exchange string
}

// dirtyEntry is what a symbol waits to be recomputed for.
type dirtyEntry struct {
	all    bool             // every pair, not only those of venues
	venues arbitrage.Venues // the venues whose inputs changed
	queued time.Time        // when it became dirty, which orders what is due
	since  time.Time        // when a message first changed it; zero if none did
	back   bool             // only a reload or a refresh marked it: it yields to a change
	pass   *reloadPass      // the reload that marked it, if one did
}

// reloadPass counts what the recompute that follows a reload leaves out, and
// reports it when the last symbol of the reload is done.
type reloadPass struct {
	funding, spread *arbitrage.Pass
	remaining       int
}

// Option configures a Worker.
type Option func(*Worker)

// WithTimings measures each recompute with t, which must be built on the store
// given to New: the worker then stores through it.
func WithTimings(t *Timings) Option {
	return func(w *Worker) { w.timings = t; w.store = t }
}

// WithMinSymbolInterval sets the least time between two recomputes of one symbol
// (config.ArbitrageWorkerConfig.MinSymbolInterval). Zero means no limit.
func WithMinSymbolInterval(d time.Duration) Option {
	return func(w *Worker) { w.minInterval = d }
}

// withClock sets the clock, for a test.
func withClock(now func() time.Time) Option {
	return func(w *Worker) { w.clock = now }
}

// New creates a Worker. st is read for the snapshot at start and at every reload,
// and written with the opportunities. The calculators are used only to compute:
// they need no store of their own.
func New(
	rc *goredis.Client,
	st store.Store,
	calc *arbitrage.Calculator,
	spreadCalc *arbitrage.SpreadCalculator,
	exchangeIDs []string,
	logger *slog.Logger,
	opts ...Option,
) *Worker {
	w := &Worker{
		store:       st,
		calc:        calc,
		spreadCalc:  spreadCalc,
		exchangeIDs: exchangeIDs,
		redis:       rc,
		logger:      logger,
		minInterval: config.DefaultMinSymbolInterval,
		clock:       time.Now,
		feeds:       make(map[string]feed, 2*len(exchangeIDs)),
		dirty:       make(map[string]*dirtyEntry),
		last:        make(map[string]time.Time),
		refreshed:   make(map[string]time.Time),
		wantMarkets: make(map[string]bool),
		asked:       make(map[arbitrage.Venue]bool),
	}
	for _, o := range opts {
		o(w)
	}
	for _, id := range exchangeIDs {
		w.feeds[rediskey.TickerPubSub(id)] = feed{tickerFeed, id}
		w.feeds[rediskey.FundingRatePubSub(id)] = feed{fundingFeed, id}
	}
	w.inputs = arbitrage.NewInputs(exchangeIDs, calc.Policy())
	return w
}

// Run subscribes to the update channels, loads the snapshot, and recomputes the
// symbols that change. It blocks until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) error {
	pubsub := w.redis.PSubscribe(ctx, patterns...)
	defer func() { _ = pubsub.Close() }()

	// Wait until Redis has confirmed every pattern, so that whatever is published
	// from here on is held for the worker, and only then read the snapshot: an
	// update that lands between the two is in the buffer and is applied after it.
	var early []*goredis.Message
	for confirmed := 0; confirmed < len(patterns); {
		v, err := pubsub.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("subscribe to the update channels: %w", err)
		}
		switch v := v.(type) {
		case *goredis.Subscription:
			confirmed++
		case *goredis.Message:
			early = append(early, v)
		}
	}
	// A subscription message after this one is a reconnection, which may have lost
	// updates. (Channel would drop it.)
	events := pubsub.ChannelWithSubscriptions(goredis.WithChannelSize(eventBuffer))
	return w.loop(ctx, events, early)
}

// loop is the worker: read every message that is waiting, recompute the symbols
// that are dirty, then read again. When nothing is due it waits for the next
// message, timer or symbol that comes due. There is no fixed delay between a
// change and its recompute: a quiet worker handles an update alone, a busy one
// gathers them.
func (w *Worker) loop(ctx context.Context, events <-chan any, early []*goredis.Message) error {
	sweep := time.NewTicker(sweepEvery)
	defer sweep.Stop()
	reload := time.NewTicker(snapshotEvery)
	defer reload.Stop()
	var logTimings <-chan time.Time // stays nil, so never fires, when not measuring
	if w.timings.enabled() {
		t := time.NewTicker(w.timings.every)
		defer t.Stop()
		logTimings = t.C
	}
	wake := time.NewTimer(time.Hour)
	wake.Stop()
	defer wake.Stop()

	w.reload(ctx)
	for _, m := range early {
		w.apply(m, w.clock())
	}
	defer w.timings.log(w.logger)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A busy worker never waits below, so it looks at its timers here too.
		select {
		case <-sweep.C:
			w.sweep(w.clock())
		case <-reload.C:
			w.needReload = true
		case <-logTimings:
			w.timings.log(w.logger)
		default:
		}
		if w.reloadDue() {
			w.reload(ctx)
		}
		if closed := w.drain(events); closed {
			return nil
		}
		if w.marketsDue() {
			w.readMarkets(ctx)
		}
		done, next := w.computeDue(ctx)
		if done > 0 && !next.IsZero() && !next.After(w.clock()) {
			continue // more is due: look at the stream, then go on
		}

		// Nothing is due now: wait for what comes first.
		wait := time.Hour
		if !next.IsZero() {
			wait = max(next.Sub(w.clock()), 0)
		}
		if !w.retryAt.IsZero() {
			wait = min(wait, max(w.retryAt.Sub(w.clock()), 0))
		}
		if len(w.wantMarkets) > 0 {
			wait = min(wait, max(w.marketsAt.Add(marketsEvery).Sub(w.clock()), 0))
		}
		wake.Reset(wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			w.handle(ev, w.clock())
		case <-sweep.C:
			w.sweep(w.clock())
		case <-reload.C:
			w.needReload = true
		case <-logTimings:
			w.timings.log(w.logger)
		case <-wake.C:
		}
	}
}

// drain reads the messages that are waiting, up to maxDrain, and reports whether
// the subscription is closed.
func (w *Worker) drain(events <-chan any) (closed bool) {
	for range maxDrain {
		select {
		case ev, ok := <-events:
			if !ok {
				return true
			}
			w.handle(ev, w.clock())
		default:
			return false
		}
	}
	return false
}

// handle takes one event of the subscription: a message, or a confirmation of a
// subscription, which after the first means the connection was lost and made
// again, and the updates published meanwhile are gone.
func (w *Worker) handle(ev any, now time.Time) {
	switch ev := ev.(type) {
	case *goredis.Message:
		w.apply(ev, now)
	case *goredis.Subscription:
		if ev.Kind != "psubscribe" {
			return
		}
		w.resubs++
		if w.resubs >= len(patterns) {
			w.resubs = 0
			w.logger.Warn("the update subscription was made again; reading everything from the store")
			w.needReload = true
		}
	}
}

// apply puts what a message carries in the inputs, and marks the symbol dirty if
// that changes one.
func (w *Worker) apply(msg *goredis.Message, now time.Time) {
	f, ok := w.feeds[msg.Channel]
	if !ok {
		return
	}
	var (
		symbol  string
		changed bool
	)
	switch f.kind {
	case tickerFeed:
		var t domain.Ticker
		if err := json.Unmarshal([]byte(msg.Payload), &t); err != nil || t.Symbol == "" || t.ExchangeID != f.exchange {
			w.unreadable(msg.Channel, err)
			return
		}
		symbol, changed = t.Symbol, w.inputs.SetTicker(t, now)
	case fundingFeed:
		var fr domain.FundingRate
		if err := json.Unmarshal([]byte(msg.Payload), &fr); err != nil || fr.Symbol == "" || fr.ExchangeID != f.exchange {
			w.unreadable(msg.Channel, err)
			return
		}
		symbol, changed = fr.Symbol, w.inputs.SetFundingRate(fr, now)
	}
	w.timings.updateRead(changed, now)
	if changed {
		w.mark(symbol, f.exchange, now, byChange)
	}
	if !w.inputs.HasMarket(f.exchange, symbol) {
		// A contract with no market makes no pair. Ask once for the venue's
		// markets; a contract that still has none after that is not asked for again
		// until the next reload, or it would keep the worker reading them.
		if k := (arbitrage.Venue{Exchange: f.exchange, Symbol: symbol}); !w.asked[k] {
			w.asked[k] = true
			w.wantMarkets[f.exchange] = true
		}
	}
}

// unreadable logs a message that is not the ticker or funding rate its channel
// carries, at most once a minute.
func (w *Worker) unreadable(channel string, err error) {
	now := w.clock()
	if now.Sub(w.lastBad) < time.Minute {
		return
	}
	w.lastBad = now
	w.logger.Warn("ignored an update that is not what its channel carries", "channel", channel, "error", err)
}

type markKind int

const (
	byChange  markKind = iota // a message changed an input
	byAging                   // an input changed with time
	byRefresh                 // its opportunities are due to be written again
	byReload                  // everything was read again
)

// mark makes a symbol dirty for a venue, or for every venue when exchange is "".
func (w *Worker) mark(symbol, exchange string, now time.Time, kind markKind) *dirtyEntry {
	e := w.dirty[symbol]
	if e == nil {
		e = &dirtyEntry{queued: now, back: true}
		w.dirty[symbol] = e
	}
	if kind == byChange || kind == byAging {
		e.back = false
	}
	if kind == byChange && e.since.IsZero() {
		e.since = now
	}
	switch {
	case exchange == "":
		e.all = true
	case !e.all:
		if e.venues == nil {
			e.venues = make(arbitrage.Venues, 2)
		}
		e.venues[exchange] = struct{}{}
	}
	return e
}

// sweep marks the symbols whose inputs changed with time alone, and those whose
// opportunities have gone refreshEvery without being written.
func (w *Worker) sweep(now time.Time) {
	for _, a := range w.inputs.Aged(now) {
		w.mark(a.Symbol, a.Exchange, now, byAging)
	}
	for symbol, at := range w.refreshed {
		if now.Sub(at) >= refreshEvery {
			w.mark(symbol, "", now, byRefresh)
		}
	}
}

func (w *Worker) reloadDue() bool {
	return w.needReload || (!w.retryAt.IsZero() && !w.clock().Before(w.retryAt))
}

// reload reads every venue's markets, tickers and funding rates from the store,
// makes them the inputs, and marks every symbol dirty. Nothing in memory is the
// system of record: this is what recovers a missed message, a flush and a start.
// A venue it cannot read keeps what is in memory, and the reload is tried again
// soon.
func (w *Worker) reload(ctx context.Context) {
	w.needReload = false
	w.retryAt = time.Time{}
	w.resubs = 0
	clear(w.wantMarkets)
	clear(w.asked)
	start := w.clock()
	w.marketsAt = start
	failed := false
	for _, id := range w.exchangeIDs {
		markets, err := w.store.ListMarkets(ctx, id)
		var tickers []domain.Ticker
		var rates []domain.FundingRate
		if err == nil {
			tickers, err = w.store.ListTickers(ctx, id)
		}
		if err == nil {
			rates, err = w.store.ListFundingRates(ctx, id)
		}
		if err != nil {
			failed = true
			if ctx.Err() == nil {
				w.logger.Warn("read the snapshot of a venue failed; keeping what is in memory", "exchange", id, "error", err)
			}
			continue
		}
		w.inputs.Replace(id, markets, tickers, rates, start)
	}
	if ctx.Err() != nil {
		return
	}
	now := w.clock()
	w.timings.snapshotLoaded(now.Sub(start))
	if failed {
		w.retryAt = now.Add(reloadRetry)
	}

	w.calc.Audit(w.inputs, now)
	w.spreadCalc.Audit(w.inputs, now)

	symbols := w.inputs.Symbols()
	pass := &reloadPass{funding: w.calc.NewPass(), spread: w.spreadCalc.NewPass(), remaining: len(symbols)}
	for _, symbol := range symbols {
		e := w.mark(symbol, "", now, byReload)
		if e.pass != nil {
			w.release(e.pass, now) // a reload that never got to this symbol
		}
		e.pass = pass
	}
	if len(symbols) == 0 {
		w.release(pass, now)
	}
}

func (w *Worker) marketsDue() bool {
	return len(w.wantMarkets) > 0 && !w.clock().Before(w.marketsAt.Add(marketsEvery))
}

// readMarkets reads the markets of the venues that an update asked for, and marks
// the symbols whose market is new or different. A venue it cannot read is asked
// for again.
func (w *Worker) readMarkets(ctx context.Context) {
	now := w.clock()
	w.marketsAt = now
	for id := range w.wantMarkets {
		markets, err := w.store.ListMarkets(ctx, id)
		if err != nil {
			if ctx.Err() == nil {
				w.logger.Warn("read the markets of a venue failed", "exchange", id, "error", err)
			}
			continue
		}
		delete(w.wantMarkets, id)
		for _, symbol := range w.inputs.SetMarkets(id, markets) {
			w.mark(symbol, id, now, byAging)
		}
	}
}

// release says one symbol of a reload's recompute is done (or will not be done by
// that reload), and reports what the reload left out when the last one is.
func (w *Worker) release(p *reloadPass, now time.Time) {
	p.remaining--
	if p.remaining <= 0 {
		w.calc.Finish(p.funding, now)
		w.spreadCalc.Finish(p.spread, now)
	}
}

// computeDue recomputes the dirty symbols that are due: the ones a message or an
// aging input changed first, oldest first, then those a reload or a refresh
// marked. A symbol recomputed less than the minimum interval ago waits, still
// dirty. It stops to read what has arrived once passBudget is spent. It returns
// how many symbols it recomputed and when it should be called again: now, if some
// that are due are left; the time the next comes due, if none are; the zero time
// if nothing is dirty.
func (w *Worker) computeDue(ctx context.Context) (done int, next time.Time) {
	if len(w.dirty) == 0 {
		return 0, time.Time{}
	}
	start := w.clock()
	type item struct {
		symbol string
		e      *dirtyEntry
	}
	due := make([]item, 0, len(w.dirty))
	for symbol, e := range w.dirty {
		if at := w.last[symbol].Add(w.minInterval); at.After(start) {
			if next.IsZero() || at.Before(next) {
				next = at
			}
			continue
		}
		due = append(due, item{symbol, e})
	}
	if len(due) == 0 {
		return 0, next
	}
	slices.SortFunc(due, func(a, b item) int {
		if a.e.back != b.e.back {
			if a.e.back {
				return 1
			}
			return -1
		}
		if c := a.e.queued.Compare(b.e.queued); c != 0 {
			return c
		}
		return strings.Compare(a.symbol, b.symbol)
	})

	defer func() { w.timings.passDone(start, done) }()
	for i, it := range due {
		if ctx.Err() != nil {
			break
		}
		if i > 0 && w.clock().Sub(start) > passBudget {
			return done, w.clock() // the rest is due; read the stream first
		}
		w.recomputeSymbol(ctx, it.symbol, it.e)
		done++
	}
	return done, next
}

// recomputeSymbol works out the opportunities of one symbol from the inputs, over
// the pairs of the venues that changed, and stores them.
func (w *Worker) recomputeSymbol(ctx context.Context, symbol string, e *dirtyEntry) {
	delete(w.dirty, symbol)
	start := w.clock()
	touched := e.venues
	full := e.all
	if full {
		touched = nil
	}
	if !e.since.IsZero() {
		w.timings.dirtyWait(start.Sub(e.since))
	}
	if w.timings.enabled() {
		for _, id := range w.exchangeIDs {
			if !touched.Has(id) {
				continue
			}
			if t, ok := w.inputs.Ticker(id, symbol); ok {
				w.timings.quoteComputed(id, t, start)
			}
		}
	}

	var fundingPass, spreadPass *arbitrage.Pass
	if e.pass != nil && full {
		fundingPass, spreadPass = e.pass.funding, e.pass.spread
	}
	now := start.UTC()

	t0 := w.clock()
	funding := w.calc.Compute(w.inputs, symbol, touched, now, fundingPass)
	w.timings.computed(domain.ArbitrageTypeFunding, w.clock().Sub(t0))
	w.write(ctx, symbol, funding)

	t0 = w.clock()
	spread := w.spreadCalc.Compute(w.inputs, symbol, touched, now, spreadPass)
	w.timings.computed(domain.ArbitrageTypeSpread, w.clock().Sub(t0))
	w.write(ctx, symbol, spread)

	w.last[symbol] = start
	switch {
	case len(funding)+len(spread) == 0:
		if full {
			delete(w.refreshed, symbol) // nothing to keep fresh
		}
	case full || w.refreshed[symbol].IsZero():
		w.refreshed[symbol] = start
	}
	if e.pass != nil {
		w.release(e.pass, start)
	}
}

// write stores the opportunities of one symbol, one at a time as the store does
// today (issue #250).
func (w *Worker) write(ctx context.Context, symbol string, rows []domain.Arbitrage) {
	for _, a := range rows {
		if err := w.store.SetArbitrage(ctx, a); err != nil && ctx.Err() == nil {
			w.logger.Warn("store arbitrage", "symbol", symbol, "type", a.Type, "error", err)
		}
	}
}
