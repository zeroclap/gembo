// Package binance implements the exchange.Exchange interface for Binance via CCXT.
package binance

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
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

	// volumeAttempts is how many times the 24 h volumes that rank the contracts
	// are asked for before the contracts are taken in the order given.
	volumeAttempts = 3
)

// fundingAPI is what a funding poll calls.
type fundingAPI interface {
	FetchFundingRates(options ...ccxt.FetchFundingRatesOptions) (ccxt.FundingRates, error)
	FetchFundingIntervals(options ...ccxt.FetchFundingIntervalsOptions) (ccxt.FundingRates, error)
}

// Client is the Binance exchange adapter.
type Client struct {
	api     *ccxtpro.Binance // REST and trading; each public WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	funding fundingAPI // api, except in tests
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

	// The book streams (bookstream.go).
	bookBudget   int                                                   // messages a second a connection is planned to carry
	bookURL      string                                                // the stream's address; a fake of it in tests
	bookStagger  time.Duration                                         // between the dialling of the connections
	bookInterval time.Duration                                         // between the SUBSCRIBE requests of one
	bookLifetime time.Duration                                         // after which a connection is replaced
	bookRaw      bool                                                  // keep each frame as its book's Info, for a recording
	volumes      func(ctx context.Context) (map[string]float64, error) // 24 h quote volume by symbol; the venue's, except in tests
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
		bookBudget:          defaultBookBudget,
		bookURL:             bookStreamURL,
		bookStagger:         bookConnStagger,
		bookInterval:        bookRequestInterval,
		bookLifetime:        bookConnLifetime,
	}
	for _, o := range opts {
		o(c)
	}
	c.api = c.newAPI()
	c.history.New = c.newAPI
	c.depthAPI.New = c.newAPI
	c.funding = c.api
	c.volumes = c.fetchVolumes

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

// Tickers starts two WebSocket subscriptions and merges them into a single
// stream: the price and volume of every contract from the aggregate
// !miniTicker@arr (WatchTickers), and the top of book of each requested contract
// from its own <symbol>@bookTicker stream (bookstream.go). Binance sends no
// bid/ask on the first, so the second is required to populate the Bid and Ask
// fields on domain.Ticker. A symbol is not published until its book has arrived:
// the price stream alone is not a quote.
//
// The books were read from the aggregate !bookTicker, which Binance sends at most
// once per symbol every 5 s: every quote was up to 5 s behind the market (issue
// #267). The per-symbol streams are real time, at about 4,000 messages a second
// for every contract together, so they are spread over several connections.
// They are not CCXT's, whose multi-symbol watch creates N goroutines via
// FutureRace (one per symbol), of which only the first to resolve exits cleanly
// and the rest leak permanently. The prices still come from CCXT's aggregate
// stream, which has 1 messageHash, 1 Future and 0 leaked goroutines per call; we
// filter it to the requested symbols on our side.
//
// Binance serves the streams from different URLs, so each has its own
// connection, which wsfeed replaces when it fails or stops delivering.
//
// The returned channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("binance: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers (all-tickers price stream, book stream per symbol)", "filter_symbols", len(symbols))

	ch := make(chan domain.Ticker, 256)
	tickerCh := make(chan ccxt.Tickers, 64)
	bookCh := make(chan []bookUpdate, 64)

	go func() {
		defer close(ch)

		go func() {
			defer close(tickerCh)
			c.watchTickersLoop(ctx, tickerCh)
		}()
		go func() {
			defer close(bookCh)
			c.watchBooks(ctx, symbols, bookCh)
		}()

		c.mergeTickerStreams(ctx, symbols, tickerCh, bookCh, ch)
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

// watchBooks runs the connections of the book streams until ctx is cancelled.
// The contracts are ranked by 24 h volume and dealt over as many connections as
// keep each under its budget (planBookShards), and each is kept by wsfeed, which
// replaces it when it fails, goes quiet or stalls. The connections are dialled
// bookStagger apart.
func (c *Client) watchBooks(ctx context.Context, symbols []string, out chan<- []bookUpdate) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	ids := make(map[string]string, len(symbols))
	var ranked []string
	for _, symbol := range c.rankByVolume(ctx, symbols) {
		id := c.markets.ID(symbol)
		if id == "" {
			c.logger.Warn("contract has no market id, so its book is not subscribed", "symbol", symbol)
			continue
		}
		ids[symbol] = id
		ranked = append(ranked, symbol)
	}
	shards := planBookShards(ranked, bookRatePerContract, c.bookBudget)
	if len(shards) == 0 {
		return
	}
	c.logger.Info("book streams planned",
		"contracts", len(ranked),
		"connections", len(shards),
		"contracts_per_connection", len(shards[0]),
		"expected_msgs_per_second_per_connection", len(shards[0])*bookRatePerContract,
		"budget_msgs_per_second", c.bookBudget,
	)

	var wg sync.WaitGroup
	for i, shard := range shards {
		shardIDs := make(map[string]string, len(shard))
		for _, symbol := range shard {
			shardIDs[symbol] = ids[symbol]
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(i) * c.bookStagger):
			}
			logger := c.logger.With("connection", i)
			wsfeed.Run(ctx, logger, c.wsTiming, func() wsfeed.Session {
				return c.openBookSession(logger, i, shardIDs, out)
			})
		}()
	}
	wg.Wait()
}

// openBookSession starts a connection to the book streams of ids and returns it
// as a wsfeed session. Its one stream hands on the newest book of each contract
// that has changed since the last.
func (c *Client) openBookSession(logger *slog.Logger, number int, ids map[string]string, out chan<- []bookUpdate) wsfeed.Session {
	conn := newBookConn(logger, c.bookURL, ids)
	conn.interval, conn.lifetime, conn.keepRaw = c.bookInterval, c.bookLifetime, c.bookRaw
	conn.start()
	return wsfeed.Session{
		Streams: []wsfeed.Stream{wsfeed.Watching(
			fmt.Sprintf("books %d", number),
			conn.next,
			func(ctx context.Context, books []bookUpdate) {
				select {
				case out <- books:
				case <-ctx.Done():
				}
			},
		)},
		Opened: func(context.Context) <-chan struct{} { return conn.opened },
		Close:  conn.close,
	}
}

// rankByVolume is symbols, the busiest contract first by 24 h volume, so that
// planBookShards can give each connection a mix. A contract whose volume cannot
// be read comes after the rest, and if none can be, symbols are taken in the
// order given: a worse spread, not a missing book.
func (c *Client) rankByVolume(ctx context.Context, symbols []string) []string {
	backoff := ccxtutil.InitialBackoff
	var err error
	for attempt := 1; attempt <= volumeAttempts && ctx.Err() == nil; attempt++ {
		var volume map[string]float64
		if volume, err = c.volumes(ctx); err == nil {
			return rankByVolume(symbols, volume)
		}
		c.logger.Warn("fetch 24 h volumes error", "error", err, "attempt", attempt)
		if attempt == volumeAttempts {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = ccxtutil.NextBackoff(backoff, maxBackoff)
	}
	c.logger.Warn("24 h volumes unknown, book streams are spread in the order the symbols were given", "error", err)
	return symbols
}

// fetchVolumes is the 24 h quote volume of each contract, from one REST call.
func (c *Client) fetchVolumes(ctx context.Context) (map[string]float64, error) {
	tickers, err := ccxtutil.WatchWithContext(ctx, func() (ccxt.Tickers, error) { return c.api.FetchTickers() })
	if err != nil {
		return nil, fmt.Errorf("binance fetch tickers: %w", err)
	}
	volume := make(map[string]float64, len(tickers.Tickers))
	for symbol, t := range tickers.Tickers {
		if t.QuoteVolume != nil {
			volume[symbol] = *t.QuoteVolume
		}
	}
	return volume, nil
}

// mergeTickerStreams joins the price updates from tickerCh with the books from
// bookCh, keeping state per symbol, and emits a domain.Ticker for every price
// update and every book. Only the given symbols are emitted, and none before its
// first book. It returns when ctx is cancelled, or when both streams have ended.
func (c *Client) mergeTickerStreams(
	ctx context.Context,
	symbols []string,
	tickerCh <-chan ccxt.Tickers,
	bookCh <-chan []bookUpdate,
	out chan<- domain.Ticker,
) {
	allowed := make(map[string]struct{}, len(symbols))
	for _, s := range symbols {
		allowed[s] = struct{}{}
	}
	state := make(map[string]*domain.Ticker)

	for tickerCh != nil || bookCh != nil {
		select {
		case <-ctx.Done():
			return

		case books, ok := <-bookCh:
			if !ok {
				bookCh = nil
				continue
			}
			for _, u := range books {
				dt := mapBidAsk(u.book, u.at, c.markets.ContractSize(ccxtutil.DerefString(u.book.Symbol)))
				if _, ok := allowed[dt.Symbol]; !ok {
					continue
				}
				merged := applyBidAskUpdate(state, dt)
				select {
				case out <- *merged:
				case <-ctx.Done():
					return
				}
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
