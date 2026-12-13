// Package gate implements the exchange.Exchange interface for Gate.io via CCXT.
package gate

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
	exchangeID         = "gate"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	maxBackoff         = 60 * time.Second
)

// Client is the Gate.io exchange adapter.
type Client struct {
	api     *ccxtpro.Gate // REST calls; each WebSocket session gets its own instance
	markets ccxtutil.MarketLoader
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	historyPage         int                                 // rows asked for per page of funding history; smaller in tests
	history             ccxtutil.ContractAPI[*ccxtpro.Gate] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Gate] // and the one order books are read with

	wsTiming  wsfeed.Timing       // zero: the defaults, except in tests
	configure func(*ccxtpro.Gate) // applied to every new instance, in tests
}

// New creates a new Gate.io client.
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

// newAPI builds a CCXT Gate instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Gate {
	apiCfg := map[string]interface{}{
		"options": map[string]any{
			"defaultType": "swap",
			"fetchMarkets": map[string]any{
				"types": []string{"swap"},
			},
		},
	}
	api := ccxtpro.NewGate(apiCfg)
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
		return nil, fmt.Errorf("gate fetch markets: %w", err)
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
// Gate.io does not return bid/ask from WatchTickers, so WatchBidsAsks is required
// to populate the Bid and Ask fields on domain.Ticker. A symbol is not published
// until its book has arrived: the price stream alone is not a quote, and Gate
// sends no book at subscribe time, only when it changes (issue #31).
//
// Each symbol is subscribed individually to avoid the goroutine leak inherent
// in CCXT's FutureRace mechanism: WatchMultiple with N symbols creates N
// goroutines, only 1 exits per call, the rest leak. With 1 symbol per call,
// FutureRace creates 1 goroutine that resolves immediately — zero leak.
// All subscriptions share the same WebSocket connection regardless of batch size.
//
// The connection is kept by wsfeed, which replaces it, CCXT instance and all,
// when it fails or stops delivering.
//
// The returned channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("gate: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers", "symbols", len(symbols))

	ch := make(chan domain.Ticker, 256)

	// Internal channels for each WebSocket stream.
	tickerCh := make(chan ccxt.Tickers, 64)
	bidAskCh := make(chan ccxt.Tickers, 64)

	go func() {
		defer close(ch)

		go func() {
			defer close(tickerCh)
			defer close(bidAskCh)
			c.watch(ctx, symbols, tickerCh, bidAskCh)
		}()

		c.mergeTickerStreams(ctx, tickerCh, bidAskCh, ch)
	}()

	return ch, nil
}

// watch runs one feed for each settlement currency, which Gate serves from its
// own URL, until ctx is cancelled.
func (c *Client) watch(ctx context.Context, symbols []string, tickers, bidsAsks chan<- ccxt.Tickers) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	var wg sync.WaitGroup
	for _, group := range ccxtutil.BySettle(symbols) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wsfeed.Run(ctx, c.logger, c.wsTiming, func() wsfeed.Session {
				return c.openSession(group, tickers, bidsAsks)
			})
		}()
	}
	wg.Wait()
}

// openSession subscribes symbols on a fresh CCXT instance. The markets must
// have been loaded.
func (c *Client) openSession(symbols []string, tickers, bidsAsks chan<- ccxt.Tickers) wsfeed.Session {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)

	streams := make([]wsfeed.Stream, 0, 2*len(symbols))
	for _, symbol := range symbols {
		streams = append(streams,
			wsfeed.Stream{
				Name: "tickers " + symbol,
				Watch: func() (ccxt.Tickers, error) {
					return api.WatchTickers(ccxt.WithWatchTickersSymbols([]string{symbol}))
				},
				Deliver: wsfeed.To(tickers),
			},
			wsfeed.Stream{
				Name: "bids/asks " + symbol,
				Watch: func() (ccxt.Tickers, error) {
					return api.WatchBidsAsks(ccxt.WithWatchBidsAsksSymbols([]string{symbol}))
				},
				Deliver: wsfeed.To(bidsAsks),
			},
		)
	}
	return wsfeed.NewSession(&api.BaseExchange, streams)
}

// mergeTickerStreams reads from the ticker and bid/ask channels, maintains
// in-memory state per symbol, and emits a domain.Ticker on every update from
// either source, except for a price update of a symbol that has no book yet.
func (c *Client) mergeTickerStreams(
	ctx context.Context,
	tickerCh <-chan ccxt.Tickers,
	bidAskCh <-chan ccxt.Tickers,
	out chan<- domain.Ticker,
) {
	state := make(map[string]*domain.Ticker)

	for tickerCh != nil || bidAskCh != nil {
		select {
		case <-ctx.Done():
			return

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

		case tickers, ok := <-bidAskCh:
			if !ok {
				bidAskCh = nil
				continue
			}
			now := time.Now().UTC()
			for _, t := range tickers.Tickers {
				dt := mapBidAsk(t, now, c.markets.ContractSize(ccxtutil.DerefString(t.Symbol)))
				if dt.Symbol == "" {
					continue
				}
				merged := applyBidAskUpdate(state, dt)
				select {
				case out <- *merged:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// FundingRates periodically polls Gate.io for perpetual funding rates and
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
