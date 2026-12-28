// Package bitget implements base.Exchange for Bitget's USDT-margined
// perpetuals through CCXT's bitget class (issue #247). Public data only: no
// keys, no orders.
//
// # What is read from it that its documentation does not say
//
// Observed against the venue on 2026-12-28; check these again if it changes.
//
//   - No field marks a pre-market contract. One whose index has no source
//     outside Bitget is taken as one (index.go): 6 of 927 contracts then
//     (OPENAI, MOONSHOT, H100, B200, OURA and POLYMARKET), each with
//     BITGET_CROSS alone.
//   - The asset class is the isRwa field (YES or NO). It agreed with the
//     instrumentType of /api/v3/market/instruments on every contract: YES for
//     stocks, ETFs, indices, metals, energy and forex. PAXG and XAUT are YES,
//     so they pair only with a venue that also files them as TradFi.
//   - Order amounts, the order book and the sizes at the best bid and ask are
//     in units of the base asset: a contract is one unit. A minute's trades
//     added up to its candle's base volume, and size times price to its USDT
//     volume, on each of seven contracts.
//   - change24h is a fraction over a rolling 24 h from open24h, the price at
//     the minute boundary 24 h before (ccxtutil's change_24h.go).
//
// The funding history is read as numbered pages of at most 100 rows, page 1 the
// newest; BTC's went back 270 settlements, to 90 days before. The request and
// subscription limits are the documented ones.
//
// # Markets
//
// CCXT's own market load reads six product types, three of them Bitget's demo
// ones, and the list of currencies. The adapter reads one, USDT-FUTURES
// (/api/v2/mix/market/contracts), and hands the parsed contracts to each
// instance it builds (loadContracts).
//
// CCXT gets a contract's amount step wrong when Bitget states more decimals
// (volumePlace) than its sizeMultiplier has: "0.1" with "2" is read as 0.01.
// ccxtutil.MapMarket takes the step from sizeMultiplier.
//
// # Quotes
//
// One channel, "ticker", carries a contract's best bid and ask with their
// sizes, its last price and its 24 h volume, so nothing is merged or polled.
// Bitget documents a push on a change every 300 to 400 ms. A ticker with no bid
// and no ask is not published. A connection holds at most shardSize contracts
// (Bitget recommends under 50 channels), subscribes them subscribeGap apart (it
// disconnects a client that sends over 10 messages a second), and connections
// are dialled connStagger apart and replaced no sooner than reconnectMax allows
// for (300 connection requests per address in 5 minutes).
//
// # Funding
//
// The current rate, the next settlement and the interval of every contract come
// from one call, /api/v2/mix/market/current-fund-rate, which CCXT makes only
// when it is named: its default is the ticker list, which states neither the
// next settlement nor the interval. The call has no mark or index price.
package bitget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

const (
	exchangeID = "bitget"
	// productType is Bitget's name for its USDT-margined futures.
	productType = "USDT-FUTURES"

	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	maxBackoff         = 60 * time.Second

	// shardSize is the most contracts one connection subscribes. Bitget takes
	// up to 1,000 channels and recommends fewer than 50.
	shardSize = 45
	// subscribeGap is the least time between two subscribe messages on one
	// connection: Bitget disconnects one that sends over 10 messages a second.
	subscribeGap = 150 * time.Millisecond
	// connStagger spaces the first dials of the connections.
	connStagger = 500 * time.Millisecond
	// reconnectMax is the longest wait before a connection is replaced. It is
	// longer than wsfeed's default: at one dial every 15 s, 15 connections stay
	// under Bitget's 300 connection requests in 5 minutes.
	reconnectMax = 15 * time.Second
)

// Client is the Bitget exchange adapter.
type Client struct {
	api     *ccxtpro.Bitget // REST calls; each WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	history             ccxtutil.ContractAPI[contracts] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[contracts] // and the one order books are read with
	indexAPI            [indexReaders]*ccxtpro.Bitget   // one for each reader of the index sources
	index               *indexReader
	historyOrder        ccxtutil.PageOrder // whether Bitget's history pages have been seen to go back in time

	wsTiming  wsfeed.Timing         // the defaults where zero
	configure func(*ccxtpro.Bitget) // applied to every new instance, in tests
}

// New creates a new Bitget client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		wsTiming:            wsfeed.Timing{ReconnectMax: reconnectMax},
	}
	for _, o := range opts {
		o(c)
	}
	c.api = c.newAPI()
	// An instance each: CCXT does not say that one can be called from
	// several goroutines.
	for i := range c.indexAPI {
		c.indexAPI[i] = c.newAPI()
	}
	c.index = newIndexReader()
	c.history.New = c.newContracts
	c.depthAPI.New = c.newContracts

	return c
}

// newAPI builds a CCXT Bitget instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Bitget {
	api := ccxtpro.NewBitget(map[string]any{
		"options": map[string]any{"defaultType": "swap"},
	})
	if c.configure != nil {
		c.configure(api)
	}
	return api
}

// contracts is an instance whose LoadMarkets loads the USDT perpetuals only.
type contracts struct{ *ccxtpro.Bitget }

// LoadMarkets loads the instance's markets with loadContracts.
func (c contracts) LoadMarkets(...any) (map[string]ccxt.MarketInterface, error) {
	return loadContracts(c.Bitget)
}

func (c *Client) newContracts() contracts { return contracts{c.newAPI()} }

// loadContracts gives api the venue's USDT perpetuals as its markets, the first
// time it is called, and returns them.
func loadContracts(api *ccxtpro.Bitget) (map[string]ccxt.MarketInterface, error) {
	// With markets set, CCXT's LoadMarkets returns them and reads nothing.
	if api.Markets != nil {
		if loaded, err := api.LoadMarkets(); err == nil && len(loaded) > 0 {
			return loaded, nil
		}
	}
	raw, err := fetchContracts(api)
	if err != nil {
		return nil, err
	}
	api.MarketsMutex.Lock()
	api.SetMarkets(ccxt.MarketInterfacesToList(raw))
	api.MarketsMutex.Unlock()
	return api.LoadMarkets()
}

// fetchContracts reads the USDT-margined perpetuals with one call and parses
// them as CCXT's own market load does. An empty list is an error: it would
// clear the markets.
func fetchContracts(api *ccxtpro.Bitget) (markets []ccxt.MarketInterface, err error) {
	r := <-api.PublicMixGetV2MixMarketContracts(map[string]any{"productType": productType})
	if r.Err != nil {
		return nil, r.Err
	}
	rows, _ := r.Value["data"].([]any)
	// CCXT's parser panics on a row it cannot read.
	defer func() {
		if p := recover(); p != nil {
			markets, err = nil, fmt.Errorf("parse contracts: %v", p)
		}
	}()
	for _, row := range rows {
		m := ccxt.NewMarketInterface(api.ParseMarket(row))
		if ccxtutil.DerefBool(m.Swap) && ccxtutil.DerefString(m.Settle) == "USDT" {
			markets = append(markets, m)
		}
	}
	if len(markets) == 0 {
		return nil, errors.New("no USDT perpetuals returned")
	}
	return markets, nil
}

// loadMarkets is a ccxtutil.LoadMarketsFunc for the client's REST instance.
func (c *Client) loadMarkets(...any) (map[string]ccxt.MarketInterface, error) {
	return loadContracts(c.api)
}

// ID satisfies exchange.Exchange.
func (c *Client) ID() string { return exchangeID }

// Run reads the index sources Markets asks for, until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	c.index.run(ctx, c.logger, c.readIndex)
	return ctx.Err()
}

// Markets fetches every USDT perpetual via REST and returns them as
// domain.Market. A contract's trading status is unknown until Run has read the
// sources of its index.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := fetchContracts(c.api)
	if err != nil {
		return nil, fmt.Errorf("bitget fetch markets: %w", err)
	}
	c.index.annotate(raw, time.Now())

	markets := make([]domain.Market, 0, len(raw))
	now := time.Now().UTC()
	for _, m := range raw {
		markets = append(markets, mapMarket(m, now))
	}
	return markets, nil
}

// MarketsPending implements base.LateMarkets: the index sources of a contract of
// the last Markets have not been asked for yet.
func (c *Client) MarketsPending() bool { return c.index.pending() }

// Tickers subscribes the ticker channel of each symbol, spread over connections
// of at most shardSize, each kept by wsfeed, which replaces it, CCXT instance
// and all, when it fails or stops delivering. The channel is closed when ctx is
// cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("bitget: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers", "symbols", len(symbols), "connections", len(shards(symbols)))

	ch := make(chan domain.Ticker, 256)

	go func() {
		defer close(ch)
		c.watch(ctx, symbols, ch)
	}()

	return ch, nil
}

// shards splits symbols, in order, into the groups one connection each holds.
func shards(symbols []string) [][]string {
	return slices.Collect(slices.Chunk(symbols, shardSize))
}

// watch runs one feed for each shard until ctx is cancelled.
func (c *Client) watch(ctx context.Context, symbols []string, out chan<- domain.Ticker) {
	if !c.markets.Wait(ctx, c.logger, c.loadMarkets) {
		return
	}
	var wg sync.WaitGroup
	for i, shard := range shards(symbols) {
		wg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(i) * connStagger):
			}
			wsfeed.Run(ctx, c.logger.With("connection", i), c.wsTiming, func() wsfeed.Session {
				return c.openSession(ctx, shard, out)
			})
		})
	}
	wg.Wait()
}

// openSession subscribes symbols on a fresh CCXT instance. The markets must
// have been loaded.
func (c *Client) openSession(ctx context.Context, symbols []string, out chan<- domain.Ticker) wsfeed.Session {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)

	deliver := func(ctx context.Context, tickers ccxt.Tickers) {
		now := time.Now().UTC()
		for _, t := range tickers.Tickers {
			dt := mapTicker(t, now, c.markets.ContractSize(ccxtutil.DerefString(t.Symbol)))
			// A contract that is not USDT-quoted and settled is not among the
			// markets and has no unified symbol.
			if !strings.Contains(dt.Symbol, "/") || !ccxtutil.HasBook(dt) {
				continue
			}
			select {
			case out <- dt:
			case <-ctx.Done():
				return
			}
		}
	}

	// Done when the session is closed, so that a subscribe still waiting for
	// its turn is not made on a thrown-away instance: CCXT leaves a goroutine
	// waiting for good on each call that reaches a connection that never opened.
	ctx, cancel := context.WithCancel(ctx)
	pace := pacer.New(1, subscribeGap)
	streams := make([]wsfeed.Stream, 0, len(symbols))
	for _, symbol := range symbols {
		subscribed := false
		streams = append(streams, wsfeed.Stream{
			Name: "tickers " + symbol,
			Watch: func() (ccxt.Tickers, error) {
				// Only the first call sends a subscribe message.
				if !subscribed {
					if err := pace.Wait(ctx); err != nil {
						return ccxt.Tickers{}, err
					}
					subscribed = true
				}
				t, err := api.WatchTicker(symbol)
				if err != nil {
					return ccxt.Tickers{}, err
				}
				return ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: t}}, nil
			},
			Deliver: deliver,
		})
	}
	session := wsfeed.NewSession(&api.BaseExchange, streams)
	discard := session.Close
	session.Close = func() {
		cancel()
		discard()
	}
	return session
}

// FundingRates periodically polls Bitget for perpetual funding rates and emits
// each rate to the returned channel. The channel is closed when ctx is
// cancelled.
func (c *Client) FundingRates(ctx context.Context) (<-chan domain.FundingRate, error) {
	ch := make(chan domain.FundingRate, 256)

	go func() {
		defer close(ch)

		if !c.markets.Wait(ctx, c.logger, c.loadMarkets) {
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

// fetchFundingRates reads the current rate, the next settlement and the
// interval of every USDT perpetual.
func (c *Client) fetchFundingRates() (ccxt.FundingRates, error) {
	return c.api.FetchFundingRates(ccxt.WithFetchFundingRatesParams(map[string]any{
		"method":      "publicMixGetV2MixMarketCurrentFundRate",
		"productType": productType,
	}))
}

func (c *Client) pollFundingRates(ctx context.Context, ch chan<- domain.FundingRate) {
	backoff := ccxtutil.InitialBackoff
	for {
		if ctx.Err() != nil {
			return
		}

		rates, err := c.fetchFundingRates()
		if err != nil {
			if ccxtutil.IsRetryable(err) {
				c.logger.Warn("fetch funding rates error, retrying", "error", err, "backoff", backoff)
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
			// A contract listed since the markets were loaded comes under the
			// venue's own name, which is no symbol.
			if !strings.Contains(dfr.Symbol, "/") {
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
