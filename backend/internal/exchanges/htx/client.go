// Package htx implements base.Exchange for HTX's (formerly Huobi) USDT-margined
// perpetuals through CCXT (issue #244). Public data only: no keys, no orders.
//
// # What was checked against the venue
//
// The adapter was first written from HTX's documentation. On 2026-12-27
// integration_test.go passed against HTX, and the recording in testdata/fixtures
// is from that day. What is read from HTX but not from its documentation, and so
// is the first thing to look at when something is off:
//
//   - A contract's asset class comes from its labels, and no label marks a coin
//     (ccxtutil.AssetClassOf).
//   - No field marks a pre-market contract. One whose funding rate HTX has fixed,
//     which swap_query_elements tells and Markets adds to each contract, is
//     taken as one (ccxtutil.TradingStatusOf).
//   - Volumes count both sides of each trade and are halved (ccxtutil.MapTicker).
//     Sizes of a book's levels and of the best bid and ask are not doubled.
//   - The smallest order is min_order_volume, in contracts (issue #49;
//     ccxtutil.MapMarket). CCXT states it in coins.
//
// # Quotes
//
// The best bid and ask come from each contract's market.<contract>.bbo channel,
// which HTX sends on every change of a price or size. CCXT's WatchTicker reads
// it when told to (watchTicker.name); left alone it reads market.<contract>.detail,
// whose quote is up to half a second old and sent only on a trade.
// The last price and the 24 h figures come from the bulk REST list (FetchTickers,
// batch_merged), read for every contract in one request each pricePollInterval.
// Its own bid and ask are dropped, so that a poll never replaces a newer streamed
// quote. Nothing is published for a contract before its book has arrived.
//
// HTX takes at most 40 subscriptions a second and documents no limit of channels
// a connection, so a connection holds shardSize contracts, subscribed
// subscribeGap apart.
//
// # Funding
//
// CCXT's FetchFundingRates raises NotSupported for linear contracts since the
// bulk call was removed (issue #43), so each listed contract is asked for by
// itself (FetchFundingRate), paced to fundingRequests a second over fundingLanes
// instances. The interval is what the venue states, never assumed: the time
// between the two settlements in the reply or, where the second is missing, the
// contract's settlement_period in hours. With neither it is unknown.
//
// # Errors
//
// HTX's v5 calls answer an error with HTTP 200 and a code. CCXT raises the codes
// it knows and reads any other as an empty reply: a refused read of the funding
// history would be "nothing was paid". On the socket, CCXT hangs the connection on
// any error message, so that one refused contract would silence the hundred it
// shares it with. guardReplies makes each an error of the call it answers.
//
// # What it cannot see
//
// change_24h is null: its baseline values did not match the other venues' (issue
// #31). A coin listed since 2026 has no asset class, and neither has a stock HTX
// leaves unlabelled or a forex pair, so those appear in no opportunity. The fees
// are CCXT's constants: HTX's contract list has none.
package htx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

const (
	exchangeID         = "htx"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	// pricePollDefault is how often the last price and the 24 h figures are
	// read. One request reads every contract.
	pricePollDefault = 5 * time.Second
	maxBackoff       = 60 * time.Second

	// shardSize is the most contracts one connection subscribes.
	shardSize = 100
	// subscribeGap is the least time between two subscribe messages on one
	// connection: 20 a second, half of what HTX takes. HTX does not say whether
	// it counts them by connection or by address.
	subscribeGap = 50 * time.Millisecond

	// fundingRequests is how many funding rates are asked for a second. HTX
	// takes 240 public requests in 3 s from one address, and the collector's
	// funding history has 30 % of that.
	fundingRequests = 20
	// fundingLanes is how many of them may be in flight. Each has an instance of
	// its own. A poll of 437 contracts took 42 to 50 s of its 60 with four, and
	// 23 s with eight (2026-12-27).
	fundingLanes = 8
)

// Client is the HTX exchange adapter.
type Client struct {
	api     *ccxtpro.Htx // REST calls; each WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	pricePollInterval   time.Duration
	historyPage         int                                              // rows asked for per page of funding history; smaller in tests
	fundingAPI          [fundingLanes]ccxtutil.ContractAPI[*ccxtpro.Htx] // the instances funding rates are read with
	history             ccxtutil.ContractAPI[*ccxtpro.Htx]               // the one funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Htx]               // and the one order books are read with

	wsTiming  wsfeed.Timing      // zero: the defaults, except in tests
	configure func(*ccxtpro.Htx) // applied to every new instance, in tests
}

// New creates a new HTX client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		pricePollInterval:   pricePollDefault,
		historyPage:         historyPageMax,
	}
	for _, o := range opts {
		o(c)
	}
	c.api = c.newAPI()
	for i := range c.fundingAPI {
		c.fundingAPI[i].New = c.newAPI
	}
	c.history.New = c.newAPI
	c.depthAPI.New = c.newAPI

	return c
}

// newAPI builds a CCXT HTX instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Htx {
	api := ccxtpro.NewHtx(map[string]any{
		"options": map[string]any{
			"defaultType":    "swap",
			"defaultSubType": "linear",
			// Left alone CCXT also loads the spot and coin-margined lists.
			"fetchMarkets": map[string]any{
				"types": map[string]any{"spot": false, "linear": true, "inverse": false},
			},
			"watchTicker": map[string]any{"name": "market.{marketId}.bbo"},
		},
	})
	// CCXT would load the spot coins with the contracts, from HTX's spot host.
	api.Has["fetchCurrencies"] = false
	guardReplies(api)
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
	return ctx.Err()
}

// Markets fetches every USDT-margined contract via REST and returns them as
// domain.Market.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.contracts()
	if err != nil {
		return nil, fmt.Errorf("htx fetch markets: %w", err)
	}

	markets := make([]domain.Market, 0, len(raw))
	now := time.Now().UTC()
	for _, m := range raw {
		markets = append(markets, mapMarket(m, now))
	}
	return markets, nil
}

// Tickers merges each contract's book stream with the price list that is read
// every pricePollInterval, and emits a domain.Ticker on every update of either,
// except a price of a contract that has no book yet. The channel is closed when
// ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("htx: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers", "symbols", len(symbols), "connections", len(shards(symbols)))

	ch := make(chan domain.Ticker, 256)
	priceCh := make(chan ccxt.Tickers, 64)
	bookCh := make(chan ccxt.Tickers, 64)

	go func() {
		defer close(ch)

		go func() {
			defer close(priceCh)
			defer close(bookCh)
			if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
				return
			}
			var wg sync.WaitGroup
			wg.Go(func() { c.pollPrices(ctx, symbols, priceCh) })
			wg.Go(func() { c.watchBooks(ctx, symbols, bookCh) })
			wg.Wait()
		}()

		c.mergeTickerStreams(ctx, priceCh, bookCh, ch)
	}()

	return ch, nil
}

// shards splits symbols into the groups one connection each holds: one
// settlement currency, at most shardSize contracts.
func shards(symbols []string) [][]string {
	var out [][]string
	for _, group := range ccxtutil.BySettle(symbols) {
		for len(group) > shardSize {
			out = append(out, group[:shardSize])
			group = group[shardSize:]
		}
		out = append(out, group)
	}
	return out
}

// watchBooks runs one feed for each shard until ctx is cancelled. The markets
// must have been loaded.
func (c *Client) watchBooks(ctx context.Context, symbols []string, out chan<- ccxt.Tickers) {
	var wg sync.WaitGroup
	for _, group := range shards(symbols) {
		wg.Go(func() {
			wsfeed.Run(ctx, c.logger, c.wsTiming, func() wsfeed.Session {
				return c.openSession(ctx, group, out)
			})
		})
	}
	wg.Wait()
}

// openSession subscribes symbols' book channels on a fresh CCXT instance, one
// contract a call.
func (c *Client) openSession(ctx context.Context, symbols []string, out chan<- ccxt.Tickers) wsfeed.Session {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)

	// Done when the session is closed, so that a subscribe still waiting for
	// its turn is not made on a thrown-away instance: CCXT leaves a goroutine
	// waiting for good on each call that reaches a connection that never opened.
	ctx, cancel := context.WithCancel(ctx)
	pace := pacer.New(1, subscribeGap)
	streams := make([]wsfeed.Stream, 0, len(symbols))
	for _, symbol := range symbols {
		subscribed := false
		streams = append(streams, wsfeed.Stream{
			Name: "bbo " + symbol,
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
			Deliver: wsfeed.To(out),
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

// pollPrices reads the price list every pricePollInterval and sends what it
// holds of symbols, until ctx is cancelled.
func (c *Client) pollPrices(ctx context.Context, symbols []string, out chan<- ccxt.Tickers) {
	wanted := make(map[string]bool, len(symbols))
	for _, s := range symbols {
		wanted[s] = true
	}
	ticker := time.NewTicker(c.pricePollInterval)
	defer ticker.Stop()
	for {
		all, err := c.api.FetchTickers()
		if err != nil {
			c.logger.Warn("fetch tickers error", "error", err)
		} else {
			prices := ccxt.Tickers{Tickers: make(map[string]ccxt.Ticker, len(symbols))}
			for symbol, t := range all.Tickers {
				if wanted[symbol] {
					prices.Tickers[symbol] = t
				}
			}
			select {
			case out <- prices:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// mergeTickerStreams keeps the state of each symbol and emits it on every
// update from either source, except a price update of a symbol that has no book
// yet.
func (c *Client) mergeTickerStreams(ctx context.Context, priceCh, bookCh <-chan ccxt.Tickers, out chan<- domain.Ticker) {
	state := make(map[string]*domain.Ticker)

	for priceCh != nil || bookCh != nil {
		select {
		case <-ctx.Done():
			return

		case tickers, ok := <-priceCh:
			if !ok {
				priceCh = nil
				continue
			}
			now := time.Now().UTC()
			for _, t := range tickers.Tickers {
				dt := mapPrice(t, now)
				if dt.Symbol == "" {
					continue
				}
				merged := ccxtutil.ApplyTickerUpdate(state, dt)
				if !ccxtutil.HasBook(*merged) {
					continue
				}
				select {
				case out <- *merged:
				case <-ctx.Done():
					return
				}
			}

		case tickers, ok := <-bookCh:
			if !ok {
				bookCh = nil
				continue
			}
			now := time.Now().UTC()
			for _, t := range tickers.Tickers {
				dt := mapBidAsk(t, now, c.markets.ContractSize(ccxtutil.DerefString(t.Symbol)))
				if dt.Symbol == "" {
					continue
				}
				merged := ccxtutil.ApplyBidAskUpdate(state, dt)
				select {
				case out <- *merged:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// FundingRates periodically reads the funding rate of every USDT perpetual that
// trades and emits each to the returned channel as it is read. The channel is
// closed when ctx is cancelled.
func (c *Client) FundingRates(ctx context.Context) (<-chan domain.FundingRate, error) {
	ch := make(chan domain.FundingRate, 256)

	go func() {
		defer close(ch)

		ticker := time.NewTicker(c.fundingPollInterval)
		defer ticker.Stop()

		pace := pacer.New(fundingRequests, time.Second)
		c.pollFundingRates(ctx, pace, ch)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.pollFundingRates(ctx, pace, ch)
			}
		}
	}()

	return ch, nil
}

// pollFundingRates reads the contract list, for what is listed now, and then the
// rate of each. A contract that fails is left for the next poll and does not hold
// up the others; a refusal for asking too much ends the poll.
func (c *Client) pollFundingRates(ctx context.Context, pace *pacer.Pacer, ch chan<- domain.FundingRate) {
	contracts, ok := c.fundingContracts(ctx)
	if !ok {
		return
	}

	queue := make(chan ccxt.MarketInterface, len(contracts))
	for _, m := range contracts {
		queue <- m
	}
	close(queue)

	var (
		wg      sync.WaitGroup
		refused atomic.Bool
		read    atomic.Int64
		mu      sync.Mutex
		failed  int
		example error
	)
	for lane := range c.fundingAPI {
		wg.Go(func() {
			for m := range queue {
				if refused.Load() || pace.Wait(ctx) != nil {
					return
				}
				fr, err := c.fetchFundingRate(lane, m)
				if err != nil {
					if ccxtutil.IsRefusal(err) {
						refused.Store(true)
					}
					mu.Lock()
					failed++
					if example == nil {
						example = err
					}
					mu.Unlock()
					continue
				}
				read.Add(1)
				select {
				case ch <- mapFundingRate(fr, time.Now().UTC()):
				case <-ctx.Done():
					return
				}
			}
		})
	}
	wg.Wait()

	if failed > 0 && ctx.Err() == nil {
		c.logger.Warn("fetch funding rates incomplete",
			"contracts", len(contracts), "read", read.Load(), "failed", failed, "refused", refused.Load(), "error", example)
	}
}

// fundingContracts are the USDT perpetuals that trade now. It retries until the
// list is read, and reports false once ctx is done or the venue rejects the call.
func (c *Client) fundingContracts(ctx context.Context) ([]ccxt.MarketInterface, bool) {
	backoff := ccxtutil.InitialBackoff
	for ctx.Err() == nil {
		raw, err := c.api.FetchMarkets()
		if err == nil {
			var out []ccxt.MarketInterface
			for _, m := range raw {
				if hasFunding(m) {
					out = append(out, m)
				}
			}
			if len(out) == 0 {
				c.logger.Error("fetch funding rates: no USDT perpetual is trading", "contracts", len(raw))
			}
			return out, true
		}
		if !ccxtutil.IsRetryable(err) {
			c.logger.Error("fetch funding rates: contract list fatal error", "error", err)
			return nil, false
		}
		c.logger.Warn("fetch funding rates: contract list error, retrying", "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = ccxtutil.NextBackoff(backoff, maxBackoff)
	}
	return nil, false
}

// fetchFundingRate reads the rate of the contract m with the lane's instance. The
// interval is filled in from m where the reply does not give it.
func (c *Client) fetchFundingRate(lane int, m ccxt.MarketInterface) (ccxt.FundingRate, error) {
	symbol := ccxtutil.DerefString(m.Symbol)
	api, err := c.fundingAPI[lane].For(symbol)
	if err != nil {
		return ccxt.FundingRate{}, fmt.Errorf("htx fetch funding rate %s: %w", symbol, err)
	}
	fr, err := api.FetchFundingRate(symbol)
	if err != nil {
		return ccxt.FundingRate{}, fmt.Errorf("htx fetch funding rate %s: %w", symbol, err)
	}
	// CCXT makes a row with nothing in it of a reply that holds none. A missing
	// rate is not a rate of zero.
	if fr.FundingRate == nil {
		return ccxt.FundingRate{}, fmt.Errorf("htx fetch funding rate %s: %w", symbol, errNoRate)
	}
	return withInterval(fr, m), nil
}

// errNoRate is a reply that states no funding rate.
var errNoRate = errors.New("the reply holds no rate")
