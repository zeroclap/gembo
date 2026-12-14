// Package okx implements the exchange.Exchange interface for OKX via CCXT.
package okx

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
	exchangeID         = "okx"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	maxBackoff         = 60 * time.Second

	// maxSymbolsPerConn keeps each WebSocket connection under OKX's limit of
	// 480 subscribe requests per connection per hour: beyond it OKX answers
	// error 60014 "Requests too frequent" and those symbols never get a ticker.
	// Every symbol is one request, and the other half of the budget is left for
	// resubscribing after errors.
	maxSymbolsPerConn = 240
	// connStagger spaces the dialling of ticker connections: OKX limits new
	// connections to 3 per second per IP.
	connStagger = 500 * time.Millisecond
)

// Client is the OKX exchange adapter.
type Client struct {
	api     *ccxtpro.Okx // REST and trading; each public WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	historyPage         int                                // rows asked for per page of funding history; smaller in tests
	history             ccxtutil.ContractAPI[*ccxtpro.Okx] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Okx] // and the one order books are read with

	// Credentials for authenticated trading methods.
	apiKey     string
	secret     string
	passphrase string

	// marginModes is the margin mode SetMarginMode last gave each symbol, for the
	// orders to be sent in (see orderMarginMode).
	marginModes sync.Map

	wsTiming wsfeed.Timing // zero: the defaults, except in tests
	// positionStats counts the sessions of the position stream (issue #68).
	positionStats wsfeed.Stats
	configure     func(*ccxtpro.Okx) // applied to every new instance, in tests
}

// New creates a new OKX client.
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

	return c
}

// newAPI builds a CCXT OKX instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Okx {
	apiCfg := map[string]interface{}{
		"options": map[string]any{
			"defaultType": "swap",
			"fetchMarkets": map[string]any{
				"types": []string{"swap"},
				// "types": []string{"spot", "swap"},
			},
		},
	}
	if c.apiKey != "" {
		apiCfg["apiKey"] = c.apiKey
	}
	if c.secret != "" {
		apiCfg["secret"] = c.secret
	}
	if c.passphrase != "" {
		apiCfg["password"] = c.passphrase
	}
	api := ccxtpro.NewOkx(apiCfg)
	if c.apiKey != "" {
		// Only a keyed instance signs requests (see textHeaders).
		api.DerivedExchange = textHeaders{api}
	}
	if c.configure != nil {
		c.configure(api)
	}
	return api
}

// ID satisfies exchange.Exchange.
func (c *Client) ID() string { return exchangeID }

// Run blocks until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	<-ctx.Done()

	// Close WebSockets with a timeout to prevent hanging
	done := make(chan struct{})
	go func() {
		c.api.Close()
		close(done)
	}()

	select {
	case <-done:
		c.logger.Info("websocket closed cleanly", "exchange", "okx")
	case <-time.After(3 * time.Second):
		c.logger.Warn("websocket close timeout, forcing shutdown", "exchange", "okx")
	}

	return ctx.Err()
}

// Markets fetches all available markets via REST.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.api.FetchMarkets()
	if err != nil {
		return nil, fmt.Errorf("okx fetch markets: %w", err)
	}

	markets := make([]domain.Market, 0, len(raw))
	now := time.Now().UTC()
	for _, m := range raw {
		dm := mapMarket(m, now)
		markets = append(markets, dm)
	}
	return markets, nil
}

// Tickers starts WebSocket subscriptions and returns a channel of domain.Ticker.
// Each symbol is subscribed individually. Symbols are spread over as many
// WebSocket connections as OKX's per-connection request limit requires (see
// maxSymbolsPerConn), each kept by wsfeed, which replaces it, CCXT instance and
// all, when it fails or stops delivering.
// The channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("okx: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers", "exchange", "okx", "symbols", len(symbols))

	ch := make(chan domain.Ticker, 256)

	go func() {
		defer close(ch)
		c.watch(ctx, symbols, ch)
	}()

	return ch, nil
}

// watch runs one feed for each connection's share of symbols until ctx is
// cancelled.
func (c *Client) watch(ctx context.Context, symbols []string, out chan<- domain.Ticker) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	var wg sync.WaitGroup
	for i, shard := range shardSymbols(symbols, maxSymbolsPerConn) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(i) * connStagger):
			}
			wsfeed.Run(ctx, c.logger.With("connection", i), c.wsTiming, func() wsfeed.Session {
				return c.openSession(shard, out)
			})
		}()
	}
	wg.Wait()
}

// shardSymbols splits symbols, in order, into groups of at most size.
func shardSymbols(symbols []string, size int) [][]string {
	var shards [][]string
	for len(symbols) > size {
		shards = append(shards, symbols[:size])
		symbols = symbols[size:]
	}
	if len(symbols) > 0 {
		shards = append(shards, symbols)
	}
	return shards
}

// openSession subscribes symbols on a fresh CCXT instance. The markets must
// have been loaded.
func (c *Client) openSession(symbols []string, out chan<- domain.Ticker) wsfeed.Session {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)

	deliver := func(ctx context.Context, tickers ccxt.Tickers) {
		now := time.Now().UTC()
		for _, t := range tickers.Tickers {
			dt := mapTicker(t, now, c.markets.ContractSize(ccxtutil.DerefString(t.Symbol)))
			if dt.Symbol == "" {
				continue
			}
			select {
			case out <- dt:
			case <-ctx.Done():
				return
			}
		}
	}

	streams := make([]wsfeed.Stream, 0, len(symbols))
	for _, symbol := range symbols {
		streams = append(streams, wsfeed.Stream{
			Name: "tickers " + symbol,
			Watch: func() (ccxt.Tickers, error) {
				return api.WatchTickers(ccxt.WithWatchTickersSymbols([]string{symbol}))
			},
			Deliver: deliver,
		})
	}
	return wsfeed.NewSession(&api.BaseExchange, streams)
}

// FundingRates periodically polls OKX for perpetual funding rates.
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

		rates, err := c.api.FetchFundingRates()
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

		now := time.Now().UTC()
		for _, fr := range rates.FundingRates {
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
