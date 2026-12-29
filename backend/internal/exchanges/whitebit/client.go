// Package whitebit implements base.Exchange and base.PrivateExchange for
// WhiteBIT's USDT perpetuals (issue #337). Public data comes through CCXT, which
// is given no key: the private side is signed and sent by the adapter itself
// (api.go). WhiteBIT has no testnet or sandbox.
//
// What differs on the private side:
//
//   - A credential is an API key and its secret. Gembo reads and trades: the key
//     needs no permission to withdraw or to transfer.
//   - Cross margin alone, and one leverage for the whole account, which WhiteBIT
//     changes only while the account holds no position and no order
//     (trader.cross_margin_exchanges names the venue; trading.go).
//   - One-way mode is assumed. An account in hedge mode is refused before the
//     first order and never switched.
//   - A lookup by client order ID never says that an order does not exist, so an
//     order whose reply was lost and which the venue does not list is left
//     unknown, for the operator (trading.go).
//   - There is no ledger: one is put together from the trades, the positions
//     history, the funding payments and the transfers (ledger.go).
//   - A liquidation and an auto-deleveraging are told by the client order ID the
//     venue gives the order (account.go).
//
// No order has been sent with it. Not seen on a real account: the reply to an
// order, a trade, a position, a funding payment, a row of the positions history
// and a liquidation.
//
// Quotes come from the venue's bookTicker stream, which is read by a client of
// our own (bookstream.go). The last price, 24 h volume and 24 h change come from
// a REST poll of every market's statistics every 10 s (tickersPollDefault),
// which carries no bid or ask. Nothing is published for a contract until its
// book has arrived (ccxtutil.HasBook). Funding rates are a poll of the futures
// list, which states each contract's interval. CCXT reads neither that interval
// nor the mark and index prices there, so they are read from the raw row.
//
// A quote's time is that of the book's last change, not of the message, so a
// contract whose book has not moved for longer than the quote age limit has no
// usable quote until it does. Measured on 2026-12-29 over 5 minutes, the median
// contract's quote was at most 10 s old 87% of the time, BTC, ETH and SOL always,
// and a stock such as AAPL 35%.
//
// What it cannot see:
//
//   - A pre-market contract. WhiteBIT states no field for one, and no pre-market
//     product of its own was found. Every contract its list does not mark as
//     delisting or untradeable is read as trading (ccxtutil.TradingStatusOf). On
//     2026-12-29 none of the 391 contracts was listed as pre-market under the same
//     ticker by Binance, Bybit, Gate or OKX.
//   - What a contract tracks. WhiteBIT lists no index constituents. 389 of the 391
//     contracts had a contract of the same ticker elsewhere whose index was within
//     3% for the same asset class; WBT (the venue's own coin) and SNDKX had none.
//     Stocks are listed under tickers of its own (SNDKX, BBX), which pair with
//     nothing where another venue writes them otherwise. That is a check of
//     prices on one day and proves no identity.
//   - A delisting until it is announced: the market list then carries delistedAt,
//     and the contract stays in the list, and tradeable, until it is dropped.
//   - High and low of the last 24 h: the statistics carry neither, and no second
//     call is made for them.
//   - Funding paid before a market was listed, and anything the venue does not
//     serve in a region: its documentation says the futures endpoints may answer
//     451. Only a non-US address has been tried.
package whitebit

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	exchangeID         = "whitebit"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	tickersPollDefault = 10 * time.Second
	maxBackoff         = 60 * time.Second

	// swapType is CCXT's type for a perpetual.
	swapType = "swap"
)

// fundingAPI is what a funding poll calls.
type fundingAPI interface {
	FetchFundingRates(options ...ccxt.FetchFundingRatesOptions) (ccxt.FundingRates, error)
}

// priceAPI is what a price poll calls.
type priceAPI interface {
	FetchTickers(options ...ccxt.FetchTickersOptions) (ccxt.Tickers, error)
}

// Client is the WhiteBIT exchange adapter.
type Client struct {
	api     *ccxtpro.Whitebit // REST only; no WebSocket is opened through it
	markets ccxtutil.MarketLoader
	funding fundingAPI // api, except in tests
	prices  priceAPI   // api, except in tests
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	tickersPollInterval time.Duration
	historyPage         int                                     // rows asked for per page of funding history; smaller in tests
	history             ccxtutil.ContractAPI[*ccxtpro.Whitebit] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Whitebit] // and the one order books are read with

	wsTiming wsfeed.Timing // zero: the defaults, except in tests

	// The book stream (bookstream.go).
	bookURL  string        // the stream's address; a fake of it in tests
	bookPing time.Duration // how often the client writes to it
	bookRaw  bool          // keep each row as its book's Info, for a recording

	// private signs and sends the private requests (api.go). It holds no key
	// where none was given.
	private *privateAPI

	// The position stream (userstream.go).
	wsURL           string        // the stream's address; a fake of it in tests
	positionSilence time.Duration // after which a connection counts as dead
	positionStats   wsfeed.Stats  // what its sessions did (issue #68)

	// The replies to finished orders, newest last (trading.go).
	finalMu  sync.Mutex
	final    map[string]domain.ExchangeOrder
	finalIDs []string

	noTransfers sync.Once // the one warning of a key that may not read transfers

	configure func(*ccxtpro.Whitebit) // applied to every new instance, in tests
}

// New creates a new WhiteBIT client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		tickersPollInterval: tickersPollDefault,
		historyPage:         historyPageMax,
		bookURL:             bookStreamURL,
		bookPing:            bookPingDefault,
		private:             &privateAPI{baseURL: restURLDefault, httpClient: newPrivateHTTPClient()},
		wsURL:               bookStreamURL,
		positionSilence:     positionsSilence,
	}
	for _, o := range opts {
		o(c)
	}
	c.api = c.newAPI()
	c.history.New = c.newAPI
	c.depthAPI.New = c.newAPI
	c.funding = c.api
	c.prices = c.api

	return c
}

// newAPI builds a CCXT WhiteBIT instance. Its default market type stays spot:
// with it FetchTickers reads the statistics of every market, which carry the 24 h
// change, where the swap type would read the futures list, which does not.
func (c *Client) newAPI() *ccxtpro.Whitebit {
	api := ccxtpro.NewWhitebit(map[string]interface{}{})
	if c.configure != nil {
		c.configure(api)
	}
	return api
}

// ID satisfies exchange.Exchange.
func (c *Client) ID() string { return exchangeID }

// Run blocks until ctx is cancelled. The book stream is the adapter's own
// connection and ends with the context of Tickers, and the CCXT instance is
// used for REST only, so there is nothing to keep alive or close.
func (c *Client) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// Markets fetches the perpetual markets via REST and returns them as
// domain.Market. The venue's list holds its spot and collateral markets too,
// which are left out.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.api.FetchMarkets()
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch markets: %w", err)
	}

	markets := make([]domain.Market, 0, len(raw))
	now := time.Now().UTC()
	for _, m := range raw {
		if ccxtutil.DerefString(m.Type) != swapType {
			continue
		}
		markets = append(markets, mapMarket(m, now))
	}
	return markets, nil
}

// Tickers starts two sources and merges them into a single stream: the top of
// book of every contract from the bookTicker stream (bookstream.go), and the
// price, volume and 24 h change from a REST poll. Neither alone is a quote: the
// poll has no bid or ask, and the stream no price. A symbol is not published
// until its book has arrived.
//
// The returned channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("whitebit: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers (REST price poll, book stream)",
		"symbols", len(symbols), "poll_interval", c.tickersPollInterval)

	ch := make(chan domain.Ticker, 256)
	priceCh := make(chan ccxt.Tickers, 4)
	bookCh := make(chan []bookUpdate, 64)

	go func() {
		defer close(ch)

		go func() {
			defer close(priceCh)
			c.pollPrices(ctx, priceCh)
		}()
		go func() {
			defer close(bookCh)
			c.watchBooks(ctx, symbols, bookCh)
		}()

		c.mergeTickerStreams(ctx, symbols, priceCh, bookCh, ch)
	}()

	return ch, nil
}

// pollPrices reads every market's statistics every tickersPollInterval until ctx
// is cancelled. A failed read is logged and waits for the next.
func (c *Client) pollPrices(ctx context.Context, out chan<- ccxt.Tickers) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	timer := time.NewTicker(c.tickersPollInterval)
	defer timer.Stop()
	for {
		tickers, err := ccxtutil.WatchWithContext(ctx, c.fetchTickersRecovered)
		switch {
		case err == nil:
			select {
			case out <- tickers:
			case <-ctx.Done():
				return
			}
		case ctx.Err() != nil:
			return
		case ccxtutil.IsRetryable(err):
			c.logger.Warn("fetch tickers error", "error", err)
		default:
			c.logger.Error("fetch tickers fatal error", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// fetchTickersRecovered is FetchTickers with a panic of CCXT's turned into an
// error.
func (c *Client) fetchTickersRecovered() (result ccxt.Tickers, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("whitebit FetchTickers panic: %v", r)
		}
	}()
	return c.prices.FetchTickers()
}

// watchBooks keeps the connection to the book stream until ctx is cancelled,
// which wsfeed replaces when it fails, goes quiet or stalls.
func (c *Client) watchBooks(ctx context.Context, symbols []string, out chan<- []bookUpdate) {
	if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
		return
	}
	ids := make(map[string]string, len(symbols))
	for _, symbol := range symbols {
		id := c.markets.ID(symbol)
		if id == "" {
			c.logger.Warn("contract has no market id, so its book is not read", "symbol", symbol)
			continue
		}
		ids[symbol] = id
	}
	if len(ids) == 0 {
		return
	}
	wsfeed.Run(ctx, c.logger, c.wsTiming, func() wsfeed.Session { return c.openBookSession(ids, out) })
}

// openBookSession starts a connection to the book stream and returns it as a
// wsfeed session. Its one stream hands on the newest book of each contract that
// has changed since the last.
func (c *Client) openBookSession(ids map[string]string, out chan<- []bookUpdate) wsfeed.Session {
	conn := newBookConn(c.logger, c.bookURL, ids)
	conn.ping, conn.keepRaw = c.bookPing, c.bookRaw
	conn.start()
	return wsfeed.Session{
		Streams: []wsfeed.Stream{wsfeed.Watching(
			"books",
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

// mergeTickerStreams joins the price lists from priceCh with the books from
// bookCh, keeping state per symbol, and emits a domain.Ticker for every price
// list entry and every book. Only the given symbols are emitted, and none before
// its first book. It returns when ctx is cancelled, or when both sources have
// ended.
func (c *Client) mergeTickerStreams(
	ctx context.Context,
	symbols []string,
	priceCh <-chan ccxt.Tickers,
	bookCh <-chan []bookUpdate,
	out chan<- domain.Ticker,
) {
	allowed := make(map[string]struct{}, len(symbols))
	for _, s := range symbols {
		allowed[s] = struct{}{}
	}
	state := make(map[string]*domain.Ticker)

	for priceCh != nil || bookCh != nil {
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
				merged := ccxtutil.ApplyBidAskUpdate(state, dt)
				select {
				case out <- *merged:
				case <-ctx.Done():
					return
				}
			}

		case prices, ok := <-priceCh:
			if !ok {
				priceCh = nil
				continue
			}
			now := time.Now().UTC()
			for _, t := range prices.Tickers {
				dt := mapTicker(t, now)
				if _, ok := allowed[dt.Symbol]; !ok {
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
		}
	}
}

// FundingRates periodically polls WhiteBIT for perpetual funding rates and emits
// each rate to the returned channel.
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

		now := time.Now().UTC()
		unlisted := 0
		for _, fr := range rates.FundingRates {
			// CCXT leaves the venue's own id as the symbol of a row that is no
			// market in its list (the unified symbol of a perpetual has a ":").
			if !strings.Contains(ccxtutil.DerefString(fr.Symbol), ":") {
				unlisted++
				continue
			}
			select {
			case ch <- mapFundingRate(fr, now):
			case <-ctx.Done():
				return
			}
		}
		if unlisted > 0 {
			c.logger.Debug("funding rates of ids that are no market left out", "rows", unlisted)
		}
		return
	}
}
