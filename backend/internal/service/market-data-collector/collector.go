// Package marketdatacollector orchestrates the public-data pipeline (markets,
// tickers, funding rates) for a set of exchanges. No API credentials required.
//
// Tickers and funding rates are stored latest-first and in batches (issue #248,
// task 2 of #240). For each venue and each kind, one goroutine only takes what the
// adapter sends and keeps the newest update of each symbol (latest.go); another
// takes everything that has gathered and stores it in one pipeline
// (store.SetTickers, store.SetFundingRates), as soon as the previous write is
// done. So:
//
//   - the adapter's channel is always drained, however slow Redis is, and a
//     wsfeed session is never held up by a write;
//   - an update that a newer one of its symbol replaces before it is written is
//     never written, and is counted as superseded;
//   - nothing adds a wait: when updates are not arriving, a batch is one ticker,
//     and batches grow only while a write is in flight, to at most one update for
//     each symbol the venue lists;
//   - what is stored and published is as before, a ticker also being published on
//     its own symbol's channel (rediskey.TickerSymbolPubSub).
//
// A write that fails is logged and its batch dropped, as a failed ticker always
// was: the next update of each symbol replaces it. Nothing here is kept for
// anything but the time it waits; Redis is the store, as before.
package marketdatacollector

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/hook"
	"github.com/zeroclap/gembo/internal/pkg/latency"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	marketsPollInterval = 60 * time.Second
	// marketsPendingInterval is used instead while an adapter has something
	// still to learn of its contracts (base.LateMarkets), so that a restart does
	// not leave them without it for a whole poll interval.
	marketsPendingInterval = 5 * time.Second
)

// Collector drives the public-data pipeline.
type Collector struct {
	registry     *base.Registry
	store        store.Store
	redis        *goredis.Client
	emitter      hook.Emitter
	logger       *slog.Logger
	marketFilter domain.MarketFilter
	// exchangeFilters are the filters of the exchanges that have their own.
	exchangeFilters map[string]domain.MarketFilter

	timings      *latency.Set // nil unless WithLatencyLog turns measurement on
	timingsEvery time.Duration

	history HistoryStore // nil unless WithFundingHistory
}

// Option configures a Collector.
type Option func(*Collector)

// WithExchangeMarketFilter replaces the market filter for one exchange, one
// that quotes and settles in another asset than the rest.
func WithExchangeMarketFilter(exchangeID string, filter domain.MarketFilter) Option {
	return func(c *Collector) {
		if c.exchangeFilters == nil {
			c.exchangeFilters = make(map[string]domain.MarketFilter)
		}
		c.exchangeFilters[exchangeID] = filter
	}
}

// filterFor is the market filter of an exchange.
func (c *Collector) filterFor(exchangeID string) domain.MarketFilter {
	if f, ok := c.exchangeFilters[exchangeID]; ok {
		return f
	}
	return c.marketFilter
}

// New creates a Collector.
func New(
	registry *base.Registry,
	st store.Store,
	rc *goredis.Client,
	emitter hook.Emitter,
	logger *slog.Logger,
	marketFilter domain.MarketFilter,
	opts ...Option,
) *Collector {
	c := &Collector{
		registry:     registry,
		store:        st,
		redis:        rc,
		emitter:      emitter,
		logger:       logger,
		marketFilter: marketFilter,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Run starts all public-data exchange pipelines and blocks until ctx is
// cancelled or an unrecoverable error occurs.
func (c *Collector) Run(ctx context.Context) error {
	c.logger.Info("market-data collector starting", "exchanges", len(c.registry.All()))
	g, ctx := errgroup.WithContext(ctx)

	for _, ex := range c.registry.All() {
		ex := ex
		g.Go(func() error { return c.runExchange(ctx, ex) })
	}
	if c.timings != nil {
		g.Go(func() error {
			c.logLatency(ctx)
			return nil
		})
	}

	err := g.Wait()
	c.logger.Info("market-data collector stopped", "error", err)
	return err
}

func (c *Collector) runExchange(ctx context.Context, ex base.Exchange) error {
	c.logger.Info("starting exchange (public)", "exchange", ex.ID())
	g, ctx := errgroup.WithContext(ctx)

	// Nil where the history is not kept: the venue's adapter does not read it.
	var history *historyKeeper
	if reader, ok := ex.(base.FundingHistoryReader); ok && c.history != nil {
		history = newHistoryKeeper(ex.ID(), reader, c.history, c.logger)
		g.Go(func() error {
			history.run(ctx)
			return nil
		})
	}

	g.Go(func() error { return ex.Run(ctx) })
	g.Go(func() error { return c.marketLoop(ctx, ex, history) })
	g.Go(func() error { return c.tickerLoop(ctx, ex) })
	g.Go(func() error { return c.fundingRateLoop(ctx, ex, history) })

	err := g.Wait()
	c.logger.Info("exchange stopped (public)", "exchange", ex.ID(), "error", err)
	return err
}

func (c *Collector) marketLoop(ctx context.Context, ex base.Exchange, history *historyKeeper) error {
	c.fetchAndStoreMarkets(ctx, ex, history)

	late, _ := ex.(base.LateMarkets)
	for {
		wait := marketsPollInterval
		if late != nil && late.MarketsPending() {
			wait = marketsPendingInterval
		}
		select {
		case <-ctx.Done():
			c.logger.Info("market loop shutting down", "exchange", ex.ID())
			return ctx.Err()
		case <-time.After(wait):
			c.fetchAndStoreMarkets(ctx, ex, history)
		}
	}
}

func (c *Collector) fetchAndStoreMarkets(ctx context.Context, ex base.Exchange, history *historyKeeper) {
	markets, err := ex.Markets(ctx)
	if err != nil {
		c.logger.Error("fetch markets error", "exchange", ex.ID(), "error", err)
		return
	}

	before := len(markets)
	filter := c.filterFor(ex.ID())
	markets = domain.FilterMarkets(markets, filter)
	if !filter.IsEmpty() {
		c.logger.Debug("market filter applied",
			"exchange", ex.ID(),
			"before", before,
			"after", len(markets),
		)
	}

	for _, m := range markets {
		if err := c.store.SetMarket(ctx, m); err != nil {
			c.logger.Error("store market error",
				"exchange", ex.ID(),
				"symbol", m.Symbol,
				"error", err,
			)
			continue
		}
		c.emitMarket(ctx, m)
	}

	history.setMarkets(markets)

	c.logger.Info("markets updated", "exchange", ex.ID(), "count", len(markets))
}

func (c *Collector) tickerLoop(ctx context.Context, ex base.Exchange) error {
	markets, err := ex.Markets(ctx)
	if err != nil {
		return fmt.Errorf("fetch markets for tickers %s: %w", ex.ID(), err)
	}

	markets = domain.FilterMarkets(markets, c.filterFor(ex.ID()))

	symbols := make([]string, 0, len(markets))
	for _, m := range markets {
		symbols = append(symbols, m.Symbol)
	}

	if len(symbols) == 0 {
		c.logger.Warn("no symbols available for ticker subscription", "exchange", ex.ID())
		return nil
	}

	return c.subscribeToTickers(ctx, ex, symbols)
}

// subscribeToTickers stores the tickers of ex until its channel closes or ctx is
// done (issue #248). One goroutine only takes what the adapter sends and keeps
// the newest of each symbol; another stores everything that has gathered in one
// pipeline, as soon as it is free. So the adapter's channel is always drained,
// however slow Redis is, and an update that a newer one replaces before it is
// written is never written (it is counted as superseded).
func (c *Collector) subscribeToTickers(ctx context.Context, ex base.Exchange, symbols []string) error {
	ch, err := ex.Tickers(ctx, symbols)
	if err != nil {
		return fmt.Errorf("start tickers for %s: %w", ex.ID(), err)
	}

	pending := newLatest(func(t domain.Ticker) string { return t.Symbol })
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return drain(ctx, ch, pending, func(t domain.Ticker) { c.recordArrival(t) })
	})
	g.Go(func() error {
		return runWriter(ctx, pending, func(ctx context.Context, b batch[domain.Ticker]) {
			c.storeTickers(ctx, ex.ID(), b)
		})
	})
	return g.Wait()
}

// drain puts every update that arrives on ch into pending, and nothing else, so
// that it is always ready for the next. It closes pending when ch is closed.
func drain[T any](ctx context.Context, ch <-chan T, pending *latest[T], seen func(T)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case v, ok := <-ch:
			if !ok {
				pending.close()
				return nil
			}
			seen(v)
			pending.put(v)
		}
	}
}

// storeTickers stores one batch of an exchange's tickers in one pipeline. A
// failed pipeline is logged and the batch is dropped, as a failed ticker always
// was: the next update of each symbol replaces it, and the loop goes on.
func (c *Collector) storeTickers(ctx context.Context, exchangeID string, b batch[domain.Ticker]) {
	c.recordBacklog(exchangeID, len(b.items))
	c.recordSuperseded(exchangeID, b.replaced)

	start := time.Now()
	if err := c.store.SetTickers(ctx, b.items); err != nil {
		if ctx.Err() == nil {
			c.logger.Error("store tickers error",
				"exchange", exchangeID,
				"tickers", len(b.items),
				"error", err,
			)
		}
		return
	}
	written := time.Now()
	for _, t := range b.items {
		c.recordStored(t, start, written)
		c.emitTicker(ctx, t)
	}
}

func (c *Collector) fundingRateLoop(ctx context.Context, ex base.Exchange, history *historyKeeper) error {
	ch, err := ex.FundingRates(ctx)
	if err != nil {
		return fmt.Errorf("start funding rates for %s: %w", ex.ID(), err)
	}

	// The same path as the tickers: the newest rate of each symbol, stored in
	// one pipeline. The history sees every rate that arrives, replaced or not.
	pending := newLatest(func(fr domain.FundingRate) string { return fr.Symbol })
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := drain(ctx, ch, pending, history.observe)
		if err != nil {
			c.logger.Info("funding rate loop shutting down", "exchange", ex.ID())
		} else {
			c.logger.Info("funding rate channel closed", "exchange", ex.ID())
		}
		return err
	})
	g.Go(func() error {
		return runWriter(ctx, pending, func(ctx context.Context, b batch[domain.FundingRate]) {
			c.storeFundingRates(ctx, ex.ID(), b)
		})
	})
	return g.Wait()
}

// storeFundingRates is storeTickers for funding rates.
func (c *Collector) storeFundingRates(ctx context.Context, exchangeID string, b batch[domain.FundingRate]) {
	c.recordSuperseded(exchangeID, b.replaced)

	if err := c.store.SetFundingRates(ctx, b.items); err != nil {
		if ctx.Err() == nil {
			c.logger.Error("store funding rates error",
				"exchange", exchangeID,
				"funding_rates", len(b.items),
				"error", err,
			)
		}
		return
	}
	for _, fr := range b.items {
		c.emitFundingRate(ctx, fr)
	}
}

func (c *Collector) emitMarket(ctx context.Context, m domain.Market) {
	payload, err := json.Marshal(m)
	if err != nil {
		c.logger.Error("marshal market for event", "error", err)
		return
	}
	ev := hook.Event{
		Type:     hook.EventMarketUpdated,
		Exchange: m.ExchangeID,
		Symbol:   m.Symbol,
		Payload:  payload,
	}
	if err := c.emitter.Emit(ctx, ev); err != nil {
		c.logger.Warn("emit market event error", "exchange", m.ExchangeID, "symbol", m.Symbol, "error", err)
	}
}

func (c *Collector) emitTicker(ctx context.Context, t domain.Ticker) {
	payload, err := json.Marshal(t)
	if err != nil {
		c.logger.Error("marshal ticker for event", "error", err)
		return
	}
	ev := hook.Event{
		Type:     hook.EventTickerUpdated,
		Exchange: t.ExchangeID,
		Symbol:   t.Symbol,
		Payload:  payload,
	}
	if err := c.emitter.Emit(ctx, ev); err != nil {
		c.logger.Warn("emit ticker event error", "exchange", t.ExchangeID, "symbol", t.Symbol, "error", err)
	}
}

func (c *Collector) emitFundingRate(ctx context.Context, fr domain.FundingRate) {
	payload, err := json.Marshal(fr)
	if err != nil {
		c.logger.Error("marshal funding rate for event", "error", err)
		return
	}
	ev := hook.Event{
		Type:     hook.EventFundingUpdated,
		Exchange: fr.ExchangeID,
		Symbol:   fr.Symbol,
		Payload:  payload,
	}
	if err := c.emitter.Emit(ctx, ev); err != nil {
		c.logger.Warn("emit funding rate event error", "exchange", fr.ExchangeID, "symbol", fr.Symbol, "error", err)
	}
}
