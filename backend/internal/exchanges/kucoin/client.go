// Package kucoin implements base.Exchange for KuCoin Futures through CCXT's
// kucoinfutures class (issue #242). Public data only: no keys, no orders.
//
// # Markets
//
// On CCXT 4.5.92 kucoinfutures' FetchMarkets and LoadMarkets returned no
// markets and no error: the contract list was fetched, then dropped by a type
// assertion in the generated Go. FetchContractMarkets, which they call, returns
// every contract, so the adapter loads markets with it and hands them to the
// instance (loadContractMarkets). Every instance the adapter builds is loaded
// that way. 4.5.99 returns the markets from both again; the adapter has not been
// moved back to them.
//
// # Quotes
//
// The best bid and ask, with their sizes in contracts and the venue's time in
// nanoseconds, come from each contract's /contractMarket/tickerV2 channel
// (WatchBidsAsks), which KuCoin sends on every change of either: BTC's changed
// over 1,000 times a minute on 2026-12-18, about 120 ms after the venue's time.
// The last price and the 24 h figures come from the bulk REST ticker list
// (FetchTickers, /api/v1/contracts/active), which has no bid or ask, read for
// every contract in one request each pricePollInterval. The two are merged as
// Gate's price and book streams are, and nothing is published for a contract
// before its book has arrived.
//
// KuCoin refuses a connection more than 400 topics and closes one whose client
// sends subscribe messages too fast (seen at 10 a second, measured on
// 2026-12-18), so a connection holds at most shardSize contracts and subscribes
// them one at a time, subscribeGap apart.
//
// CCXT answers an error message from KuCoin, such as those refusals or
// "token is expired", with a panic on the goroutine that reads the socket,
// which no caller can recover and which ends the process. The adapter wraps
// each instance's message handler (guardMessages) so that such a message fails
// the connection instead, as a NetworkError, and wsfeed replaces the session.
//
// # What it cannot see
//
// change_24h is null: the ticker list's 24 h change matched the venue's candles
// for BTC and not for the other contracts checked (issue #242). A contract that
// does not trade has no book until its best price moves, and is not published
// until then.
package kucoin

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
	exchangeID         = "kucoin"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	// pricePollDefault is how often the last price and the 24 h figures are
	// read. One request reads every contract.
	pricePollDefault = 5 * time.Second
	maxBackoff       = 60 * time.Second

	// shardSize is the most contracts one connection subscribes: KuCoin
	// refuses a 401st topic.
	shardSize = 100
	// subscribeGap is the least time between two subscribe messages on one
	// connection. 400 subscriptions at this pace were accepted on 2026-12-18;
	// at 100 ms KuCoin refused them ("exceed max permits per second").
	subscribeGap = 150 * time.Millisecond
)

// Client is the KuCoin Futures exchange adapter.
type Client struct {
	api     *ccxtpro.Kucoinfutures // REST calls; each WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	pricePollInterval   time.Duration
	history             ccxtutil.ContractAPI[contracts] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[contracts] // and the one order books are read with

	wsTiming  wsfeed.Timing                // zero: the defaults, except in tests
	configure func(*ccxtpro.Kucoinfutures) // applied to every new instance, in tests
}

// New creates a new KuCoin Futures client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		pricePollInterval:   pricePollDefault,
	}
	for _, o := range opts {
		o(c)
	}
	c.api = c.newAPI()
	c.history.New = c.newContracts
	c.depthAPI.New = c.newContracts

	return c
}

// newAPI builds a CCXT KuCoin Futures instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Kucoinfutures {
	api := ccxtpro.NewKucoinfutures(map[string]any{
		"options": map[string]any{"defaultType": "swap"},
	})
	guardMessages(api)
	if c.configure != nil {
		c.configure(api)
	}
	return api
}

// contracts is an instance whose LoadMarkets loads its markets, which
// kucoinfutures' own does not.
type contracts struct{ *ccxtpro.Kucoinfutures }

// LoadMarkets loads the instance's markets with FetchContractMarkets.
func (c contracts) LoadMarkets(...any) (map[string]ccxt.MarketInterface, error) {
	return loadContractMarkets(c.Kucoinfutures)
}

func (c *Client) newContracts() contracts { return contracts{c.newAPI()} }

// loadContractMarkets gives api the venue's contracts as its markets, the first
// time it is called, and returns them.
func loadContractMarkets(api *ccxtpro.Kucoinfutures) (map[string]ccxt.MarketInterface, error) {
	// CCXT's own load would fetch the currencies and no markets.
	if !ccxt.SafeMapIsNil(api.Markets) {
		if loaded, err := api.LoadMarkets(); err == nil && len(loaded) > 0 {
			return loaded, nil
		}
	}
	raw, err := api.FetchContractMarkets()
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("no contracts returned")
	}
	api.SetMarkets(ccxt.MarketInterfacesToList(raw))
	return api.LoadMarkets()
}

// loadMarkets is a ccxtutil.LoadMarketsFunc for the client's REST instance.
func (c *Client) loadMarkets(...any) (map[string]ccxt.MarketInterface, error) {
	return loadContractMarkets(c.api)
}

// ID satisfies exchange.Exchange.
func (c *Client) ID() string { return exchangeID }

// Run blocks until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// Markets fetches every contract via REST and returns them as domain.Market.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.api.FetchContractMarkets()
	if err != nil {
		return nil, fmt.Errorf("kucoin fetch markets: %w", err)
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
		return nil, fmt.Errorf("kucoin: no symbols provided for ticker subscription")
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
			if !c.markets.Wait(ctx, c.logger, c.loadMarkets) {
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
				return c.openSession(group, out)
			})
		})
	}
	wg.Wait()
}

// openSession subscribes symbols' book channels on a fresh CCXT instance, one
// contract a call: a call for several makes CCXT start a goroutine for each
// that does not end (see the Gate adapter).
func (c *Client) openSession(symbols []string, out chan<- ccxt.Tickers) wsfeed.Session {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)

	pace := &pacer{gap: subscribeGap}
	streams := make([]wsfeed.Stream, 0, len(symbols))
	for _, symbol := range symbols {
		subscribed := false
		streams = append(streams, wsfeed.Stream{
			Name: "bids/asks " + symbol,
			Watch: func() (ccxt.Tickers, error) {
				// Only the first call sends a subscribe message.
				if !subscribed {
					pace.wait()
					subscribed = true
				}
				return api.WatchBidsAsks(ccxt.WithWatchBidsAsksSymbols([]string{symbol}))
			},
			Deliver: wsfeed.To(out),
		})
	}
	return wsfeed.NewSession(&api.BaseExchange, streams)
}

// pacer spaces the subscribe messages of one connection.
type pacer struct {
	gap  time.Duration
	mu   sync.Mutex
	next time.Time
}

// wait returns at the next free turn, at least gap after the one before.
func (p *pacer) wait() {
	p.mu.Lock()
	now := time.Now()
	at := p.next
	if at.Before(now) {
		at = now
	}
	p.next = at.Add(p.gap)
	p.mu.Unlock()
	time.Sleep(time.Until(at))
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
				dt := mapTicker(t, now)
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

// FundingRates periodically polls KuCoin Futures for perpetual funding rates
// and emits each rate to the returned channel. The channel is closed when ctx
// is cancelled.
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

func (c *Client) pollFundingRates(ctx context.Context, ch chan<- domain.FundingRate) {
	backoff := ccxtutil.InitialBackoff
	for {
		if ctx.Err() != nil {
			return
		}

		rates, err := c.api.FetchFundingRates()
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
