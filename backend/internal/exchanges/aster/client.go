// Package aster implements the exchange.Exchange and base.PrivateExchange
// interfaces for Aster's USDT perpetuals via CCXT (issue #243).
//
// The private calls are signed by an API wallet on behalf of the account's main
// wallet (credential.go). Every order goes through Gembo's order guard, as on
// any venue (internal/pkg/orderguard). CCXT's Aster client charges a builder fee
// of its own unless told not to; this adapter switches it off.
//
// Quotes come from Aster's aggregate !bookTicker stream, which is real time, read
// by a small client of our own (bookstream.go): one connection carries every
// contract. Prices, volumes and the 24 h change come from a REST poll of every
// contract's 24 h statistics every 10 s (tickersPollDefault). REST is used for
// them because Aster's aggregate ticker stream sends only the contracts that
// changed (70 of 649 in 25 s, measured 2026-12-18), so a quiet contract would
// carry no volume until its next trade, and CCXT cannot watch all of them at once. The statistics carry no bid or ask at all: the 24 h ticker of
// the old adapter, which was all it read, never moved a quote. Nothing is
// published for a contract until its book has arrived (ccxtutil.HasBook).
//
// Measured on 2026-12-18 from one host, through this adapter (exchange-probe -cadence,
// 60 s): a book is received 132 ms after the exchange stamped it at the median and
// 369 ms at the 95th percentile, the host's clock offset included, and BTC's quote
// changes every 18 ms at the median and every 2 ms in its fastest tenth. The price
// list is up to 10 s old and no decision rests on it.
//
// What it cannot see:
//
//   - What a contract tracks. Aster has no index-constituents endpoint, so the
//     proof #29 asks for cannot be made from the venue. The live books of its USDT
//     contracts were compared with those of Binance, Bybit and OKX instead: 535 of
//     the 540 that trade elsewhere were within 5% of every counterpart, three more
//     (ON, BB, QNT) differ from OKX's stocks of those names, which is another
//     class, and AI is the one collision, denied in internal/pkg/arbitrage. That is
//     a check of prices on one day and proves no identity.
//   - A contract's asset class and pre-market state come from fields the venue
//     does not document (ccxtutil.AssetClassOf, TradingStatusOf).
//   - The five PENDING_TRADING contracts, which CCXT reads as spot markets
//     because they state no contractType, are left out until they trade.
//   - The funding list holds rows of ids that are no market (SHIELD*, ids in Chinese,
//     with no book or 24 h statistics: 160 of 771 rows on 2026-12-18): they are
//     dropped.
//   - CCXT's FetchMarkets reads Aster's spot market list too, so a failure of the
//     spot endpoint fails the markets read.
//   - Aster documents a client order ID as unique among open orders only, and
//     lists no code for a duplicate. A refusal of one is read as -4116, Binance's
//     code, or as what CCXT types as a duplicate; any other code leaves the order
//     unknown, and it is asked for by its ID. A reduce-only close that is sent
//     again after the venue answered that it had no such order can be filled
//     twice, never past flat.
//   - The position stream does not say that its listen key expired. The REST read
//     beside it (internal/pkg/positionfeed) goes on, and a quiet session is
//     replaced.
//   - A liquidation has not been seen on this account: the trade list does not
//     mark one, so the venue's force order list is read beside it, as documented.
package aster

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/agentwallet"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	exchangeID         = "aster"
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
	FetchFundingIntervals(options ...ccxt.FetchFundingIntervalsOptions) (ccxt.FundingRates, error)
}

// priceAPI is what a price poll calls.
type priceAPI interface {
	FetchTickers(options ...ccxt.FetchTickersOptions) (ccxt.Tickers, error)
}

// Client is the Aster exchange adapter.
type Client struct {
	api     *ccxtpro.Aster // REST and trading; no WebSocket is opened through it
	markets ccxtutil.MarketLoader
	funding fundingAPI // api, except in tests
	prices  priceAPI   // api, except in tests
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	tickersPollInterval time.Duration
	historyPage         int                                  // rows asked for per page of funding history; smaller in tests
	history             ccxtutil.ContractAPI[*ccxtpro.Aster] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Aster] // and the one order books are read with

	// The credentials of the private calls (credential.go). agent is the API
	// wallet's address, and empty if there is no usable credential.
	account  string
	agentKey string
	agent    string

	wsTiming wsfeed.Timing // zero: the defaults, except in tests

	// positionStats counts the sessions of the position stream (issue #68).
	positionStats wsfeed.Stats

	// The book stream (bookstream.go).
	bookURL      string        // the stream's address; a fake of it in tests
	bookLifetime time.Duration // after which the connection is replaced
	bookRaw      bool          // keep each frame as its book's Info, for a recording

	configure func(*ccxtpro.Aster) // applied to every new instance, in tests
}

// New creates a new Aster client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		tickersPollInterval: tickersPollDefault,
		historyPage:         historyPageMax,
		bookURL:             bookStreamURL,
		bookLifetime:        bookConnLifetime,
	}
	for _, o := range opts {
		o(c)
	}
	if c.account != "" || c.agentKey != "" {
		agent, err := agentwallet.Address(c.account, c.agentKey)
		if err != nil {
			c.logger.Error("credential not usable, private calls will fail", "error", err)
		}
		c.agent = agent
	}
	c.api = c.newAPI()
	c.history.New = c.newAPI
	c.depthAPI.New = c.newAPI
	c.funding = c.api
	c.prices = c.api

	return c
}

// newAPI builds a CCXT Aster instance from the client's configuration.
func (c *Client) newAPI() *ccxtpro.Aster {
	options := map[string]any{
		"defaultType": swapType,
		"fetchMarkets": map[string]any{
			"types": []string{swapType},
		},
		// CCXT would otherwise add a builder fee of its own to every order, and
		// before the first signed call ask the account to approve it.
		"builderFee": false,
	}
	config := map[string]interface{}{"options": options}
	if c.agent != "" {
		// CCXT knows one wallet, whose key it signs with and whose address it
		// sends as the user. It takes that address from the key unless these two
		// options say which it is, and the signer from the third.
		config["privateKey"] = c.agentKey
		options["cachedWalletAddress"] = c.account
		options["privateKeyHashForCachedWalletAddress"] = ccxt.Hash(c.agentKey, ccxt.Keccak, "hex")
		options["signerAddress"] = c.agent
	}
	api := ccxtpro.NewAster(config)
	if c.agent != "" {
		api.DerivedExchange = uniqueNonce{api}
	}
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
// domain.Market. Aster's spot markets, which CCXT reads in the same call, and a
// contract that does not state its type yet (PENDING_TRADING) are left out.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.api.FetchMarkets()
	if err != nil {
		return nil, fmt.Errorf("aster fetch markets: %w", err)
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
// book of every contract from the aggregate !bookTicker stream (bookstream.go),
// and the price, volume and 24 h change of every contract from a REST poll.
// Neither alone is a quote: the poll has no bid or ask, and the stream no price.
// A symbol is not published until its book has arrived.
//
// The returned channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("aster: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers (REST price poll, aggregate book stream)",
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

// pollPrices reads every contract's 24 h statistics every tickersPollInterval
// until ctx is cancelled. A failed read is logged and waits for the next.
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
			err = fmt.Errorf("aster FetchTickers panic: %v", r)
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
	conn.lifetime, conn.keepRaw = c.bookLifetime, c.bookRaw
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
				merged := applyBidAskUpdate(state, dt)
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

// FundingRates periodically polls Aster for perpetual funding rates and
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
		unlisted := 0
		for _, fr := range rates.FundingRates {
			// CCXT leaves the venue's own id as the symbol of a row that is no
			// market in its list (the unified symbol of a perpetual has a ":").
			if !strings.Contains(ccxtutil.DerefString(fr.Symbol), ":") {
				unlisted++
				continue
			}
			// Aster's premium index rows state no interval.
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
		if unlisted > 0 {
			c.logger.Debug("funding rates of ids that are no market left out", "rows", unlisted)
		}
		return
	}
}
