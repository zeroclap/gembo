// Package binance implements the exchange.Exchange interface for Binance via CCXT.
package binance

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	exchangeID         = "binance"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	maxBackoff         = 60 * time.Second

	// bookSweepInterval is how often the latest book of every symbol is read
	// from CCXT's cache and the changed ones are published (see Tickers). It
	// adds at most this much to a quote that Binance itself pushes at most once
	// every 5 s.
	bookSweepInterval = 100 * time.Millisecond
)

// fundingAPI is what a funding poll calls.
type fundingAPI interface {
	FetchFundingRates(options ...ccxt.FetchFundingRatesOptions) (ccxt.FundingRates, error)
	FetchFundingIntervals(options ...ccxt.FetchFundingIntervalsOptions) (ccxt.FundingRates, error)
}

// bookCache is CCXT's latest top of book per symbol (exchange.bidsasks).
type bookCache interface {
	Load(symbol any) (any, bool)
}

// liveBooks is the book cache of the current book session. An earlier session's
// cache is no longer updated, so it is not read.
type liveBooks struct {
	cache atomic.Pointer[ccxt.TickerCache]
}

func (b *liveBooks) Load(symbol any) (any, bool) {
	cache := b.cache.Load()
	if cache == nil {
		return nil, false
	}
	return cache.Load(symbol)
}

// bookFields are the raw fields of a cached book that tell it from the last one
// published. Decoding every symbol on every sweep costs far more than
// comparing them: most books have not changed.
type bookFields struct {
	timestamp, bid, ask, bidVolume, askVolume any // CCXT stores numbers or nil
}

// Client is the Binance exchange adapter.
type Client struct {
	api     *ccxtpro.Binance // REST and trading; each public WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	funding fundingAPI // api, except in tests
	books   bookCache  // live, except in tests
	live    *liveBooks
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	historyPage         int                                    // rows asked for per page of funding history; smaller in tests
	history             ccxtutil.ContractAPI[*ccxtpro.Binance] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Binance] // and the one order books are read with

	// Credentials for authenticated trading methods.
	apiKey string
	secret string

	wsTiming wsfeed.Timing // zero: the defaults, except in tests
	// positionStats counts the sessions of the position stream (issue #68).
	positionStats wsfeed.Stats
	configure     func(*ccxtpro.Binance) // applied to every new instance, in tests
}

// New creates a new Binance client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		historyPage:         historyPageMax,
	}
	for _, o := range opts {
		o(c)
	}
	c.api = c.newAPI()
	c.history.New = c.newAPI
	c.depthAPI.New = c.newAPI
	c.funding = c.api
	c.live = &liveBooks{}
	c.books = c.live

	return c
}

// newAPI builds a CCXT Binance instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Binance {
	apiCfg := map[string]interface{}{
		"options": map[string]any{
			"defaultType": "swap",
			"fetchMarkets": map[string]any{
				"types": []string{"linear"},
			},
		},
	}
	if c.apiKey != "" {
		apiCfg["apiKey"] = c.apiKey
	}
	if c.secret != "" {
		apiCfg["secret"] = c.secret
	}
	api := ccxtpro.NewBinance(apiCfg)
	if c.configure != nil {
		c.configure(api)
	}
	return api
}

// ID satisfies exchange.Exchange.
func (c *Client) ID() string { return exchangeID }

// Run blocks until ctx is cancelled, keeping WS connections alive.
func (c *Client) Run(ctx context.Context) error {
	<-ctx.Done()

	done := make(chan struct{})
	go func() {
		c.api.Close()
		close(done)
	}()

	select {
	case <-done:
		c.logger.Info("websocket closed cleanly")
	case <-time.After(3 * time.Second):
		c.logger.Warn("websocket close timeout, forcing shutdown")
	}

	return ctx.Err()
}

// Markets fetches all available markets via REST and returns them as domain.Market.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.api.FetchMarkets()
	if err != nil {
		return nil, fmt.Errorf("binance fetch markets: %w", err)
	}

	markets := make([]domain.Market, 0, len(raw))
	now := time.Now().UTC()
	for _, m := range raw {
		dm := mapMarket(m, now)
		markets = append(markets, dm)
	}
	return markets, nil
}

// Tickers starts two WebSocket subscriptions (WatchTickers for price/volume data
// and WatchBidsAsks for bid/ask prices) and merges them into a single stream.
// Binance does not return bid/ask from WatchTickers, so WatchBidsAsks is required
// to populate the Bid and Ask fields on domain.Ticker. A symbol is not published
// until its book has arrived: the price stream alone is not a quote.
//
// We subscribe to the aggregate "all tickers" streams (!miniTicker@arr and
// !bookTicker) rather than per-symbol streams. This is critical: CCXT's
// WatchMultiple creates N goroutines via FutureRace (one per symbol), and only
// the first to resolve exits cleanly — the rest leak permanently. With the
// aggregate stream there is only 1 messageHash → 1 Future → 0 leaked goroutines
// per call. We filter to the requested symbols on our side.
//
// Binance pushes !bookTicker one symbol per frame, a symbol at most once every
// 5 s, and CCXT hands a frame only to a caller that is already waiting for it, so the
// values WatchBidsAsks returns miss a good part of the books (issue #31). Every
// frame does reach CCXT's cache first, so the books are read from there, every
// bookSweepInterval; WatchBidsAsks only keeps the subscription alive.
//
// Binance serves the two streams from different URLs, so each has its own CCXT
// instance, which wsfeed replaces when its connection fails or stops
// delivering.
//
// The returned channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("binance: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers (all-tickers stream)", "filter_symbols", len(symbols))

	ch := make(chan domain.Ticker, 256)
	tickerCh := make(chan ccxt.Tickers, 64)
	booksDone := make(chan struct{})

	go func() {
		defer close(ch)

		go func() {
			defer close(tickerCh)
			c.watchTickersLoop(ctx, tickerCh)
		}()
		go func() {
			defer close(booksDone)
			c.watchBidsAsksLoop(ctx)
		}()

		c.mergeTickerStreams(ctx, symbols, tickerCh, booksDone, ch)
	}()

	return ch, nil
}

// watchTickersLoop keeps the Binance all-tickers aggregate stream
// (!miniTicker@arr), WatchTickers with nil symbols, running until ctx is
// cancelled. This creates a single messageHash and avoids the FutureRace
// goroutine leak.
func (c *Client) watchTickersLoop(ctx context.Context, out chan<- ccxt.Tickers) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	wsfeed.Run(ctx, c.logger, c.wsTiming, func() wsfeed.Session { return c.openTickerSession(out) })
}

// watchBidsAsksLoop keeps the Binance all-book-tickers aggregate stream
// (!bookTicker), WatchBidsAsks with nil symbols, running until ctx is
// cancelled.
func (c *Client) watchBidsAsksLoop(ctx context.Context) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	wsfeed.Run(ctx, c.logger, c.wsTiming, c.openBookSession)
}

// newSessionAPI builds an instance for one WebSocket session. The markets must
// have been loaded.
func (c *Client) newSessionAPI() *ccxtpro.Binance {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	return api
}

func (c *Client) openTickerSession(out chan<- ccxt.Tickers) wsfeed.Session {
	api := c.newSessionAPI()
	return wsfeed.NewSession(&api.BaseExchange, []wsfeed.Stream{{
		Name:    "tickers all",
		Watch:   func() (ccxt.Tickers, error) { return api.WatchTickers() },
		Deliver: wsfeed.To(out),
	}})
}

// openBookSession subscribes to the books and points c.books at this session's
// cache. The values WatchBidsAsks returns are dropped: the books are read from
// the cache (see Tickers).
func (c *Client) openBookSession() wsfeed.Session {
	api := c.newSessionAPI()
	c.live.cache.Store(api.Bidsasks)
	return wsfeed.NewSession(&api.BaseExchange, []wsfeed.Stream{{
		Name:    "bids/asks all",
		Watch:   func() (ccxt.Tickers, error) { return api.WatchBidsAsks() },
		Deliver: func(context.Context, ccxt.Tickers) {},
	}})
}

// mergeTickerStreams joins the price updates from tickerCh with the books read
// from the cache, keeping state per symbol, and emits a domain.Ticker for every
// price update and every changed book. Only the given symbols are emitted, and
// none before its first book. It returns when ctx is cancelled, or when both
// streams have ended.
func (c *Client) mergeTickerStreams(
	ctx context.Context,
	symbols []string,
	tickerCh <-chan ccxt.Tickers,
	booksDone <-chan struct{},
	out chan<- domain.Ticker,
) {
	allowed := make(map[string]struct{}, len(symbols))
	for _, s := range symbols {
		allowed[s] = struct{}{}
	}
	state := make(map[string]*domain.Ticker)
	published := make(map[string]bookFields)

	sweep := time.NewTicker(bookSweepInterval)
	defer sweep.Stop()

	for tickerCh != nil || booksDone != nil {
		select {
		case <-ctx.Done():
			return

		case <-booksDone:
			booksDone = nil

		case <-sweep.C:
			if !c.publishBooks(ctx, symbols, state, published, out) {
				return
			}

		case tickers, ok := <-tickerCh:
			if !ok {
				tickerCh = nil
				continue
			}
			now := time.Now().UTC()
			for _, t := range tickers.Tickers {
				dt := mapTicker(t, now)
				if dt.Symbol == "" {
					continue
				}
				if _, ok := allowed[dt.Symbol]; !ok {
					continue
				}
				merged := applyTickerUpdate(state, dt)
				if !ccxtutil.HasBook(*merged) {
					continue
				}
				select {
				case out <- *merged:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// publishBooks emits every symbol whose cached book differs from the one last
// published. A slow consumer only delays the next sweep, which then reads the
// newest books. It reports false once ctx is cancelled.
func (c *Client) publishBooks(
	ctx context.Context,
	symbols []string,
	state map[string]*domain.Ticker,
	published map[string]bookFields,
	out chan<- domain.Ticker,
) bool {
	now := time.Now().UTC()
	for _, symbol := range symbols {
		raw, ok := c.books.Load(symbol)
		if !ok {
			continue
		}
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fields := bookFields{
			timestamp: entry["timestamp"], bid: entry["bid"], ask: entry["ask"],
			bidVolume: entry["bidVolume"], askVolume: entry["askVolume"],
		}
		if fields == published[symbol] {
			continue
		}
		dt := mapBidAsk(ccxt.NewTicker(entry), now, c.markets.ContractSize(symbol))
		if dt.Symbol == "" {
			continue
		}
		published[symbol] = fields
		merged := applyBidAskUpdate(state, dt)
		select {
		case out <- *merged:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// FundingRates periodically polls Binance for perpetual funding rates and
// emits each rate to the returned channel.
func (c *Client) FundingRates(ctx context.Context) (<-chan domain.FundingRate, error) {
	ch := make(chan domain.FundingRate, 256)

	go func() {
		defer close(ch)

		if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
			return
		}

		ticker := time.NewTicker(c.fundingPollInterval)
		defer ticker.Stop()

		c.pollFundingRates(ctx, ch)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.pollFundingRates(ctx, ch)
			}
		}
	}()

	return ch, nil
}

func (c *Client) pollFundingRates(ctx context.Context, ch chan<- domain.FundingRate) {
	backoff := ccxtutil.InitialBackoff
	for {
		if ctx.Err() != nil {
			return
		}

		rates, err := c.funding.FetchFundingRates()
		if err != nil {
			if ccxtutil.IsRetryable(err) {
				c.logger.Warn("fetch funding rates error, retrying",
					"error", err,
					"backoff", backoff,
				)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = ccxtutil.NextBackoff(backoff, maxBackoff)
				continue
			}
			c.logger.Error("fetch funding rates fatal error", "error", err)
			return
		}

		intervals, err := c.funding.FetchFundingIntervals()
		if err != nil {
			// Emitting now would replace every stored row with one of unknown
			// interval, so a transient failure is retried. The stored rows age
			// meanwhile and the staleness rules judge them.
			if ccxtutil.IsRetryable(err) {
				c.logger.Warn("fetch funding intervals error, retrying",
					"error", err,
					"backoff", backoff,
				)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = ccxtutil.NextBackoff(backoff, maxBackoff)
				continue
			}
			c.logger.Error("fetch funding intervals fatal error, intervals are unknown for this poll", "error", err)
		} else {
			c.logger.Debug("fetched funding intervals", "count", len(intervals.FundingRates))
		}

		now := time.Now().UTC()
		for _, fr := range rates.FundingRates {
			// Binance's funding rate API doesn't include the interval.
			fr = withReportedInterval(fr, intervals.FundingRates)

			dfr := mapFundingRate(fr, now)
			if dfr.Symbol == "" {
				continue
			}
			select {
			case ch <- dfr:
			case <-ctx.Done():
				return
			}
		}
		return
	}
}
