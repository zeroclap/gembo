// Package hyperliquid implements the exchange.Exchange interface for the
// perpetuals of Hyperliquid's main dex (issue #246). Public data needs no key;
// with the two wallets of an account (credential.go) it is a
// base.PrivateExchange too.
//
// The contracts are margined and settled in USDC, and CCXT names them
// BASE/USDC:USDC, but the venue prices them in USDT, except HYPE and PURR. A
// contract priced in USDT is BASE/USDT:USDT to Gembo, so that it pairs with the
// other venues' contracts, and every symbol this adapter gives or takes is that
// name (issue #339; ccxtutil.SharedSymbol). Its market's settle asset stays
// USDC, which is what is paid. A contract of a coin named with a k (kPEPE) is a
// unit of 1,000 tokens, named 1000PEPE.
//
// Contracts pair by name, so the names were checked on 2026-12-29 (issue #339):
// of the 175 live contracts besides HYPE and PURR, the venue's oracle price was
// within 2% of every other venue's index (OKX: mark) price of the same name for
// all but INIT, one coin whose spot and perpetual prices had come apart on every
// venue. MEME on Aster was far off and is settling there. 1000NEIRO pairs with
// nothing: Binance, OKX and Aster list that coin per unit and Bybit under
// another name. 1000SHIB pairs with Binance and Aster and not with Bybit, which
// writes SHIB1000. A contract listed since is paired unchecked, as on any venue
// (internal/pkg/arbitrage/identity.go).
//
// Quotes come from the venue's bbo WebSocket subscription, one per contract on
// one connection, read by a small client of our own (bookstream.go): CCXT 4.5.92
// has no call for it, and its l2Book watch is documented as sending 5 levels
// every 0.5 s. Prices and volumes come from a REST poll of the metaAndAssetCtxs
// info request every 10 s. That reply states no last trade, so the price is the
// middle of the book (midPx), or the mark price where there is no middle.
// Nothing is published for a contract until its bbo has arrived.
//
// The funding rate is read with CCXT's FetchFundingRates, and the interval and
// the time of the next payment from the venue's predictedFundings request (its
// HlPerp entry). CCXT states a fixed interval of 1 h and computes the time, and
// neither is taken. A contract that request does not state has an unknown
// interval.
//
// Observed on 2026-12-27 (issue #246):
//
//   - A size is in units of the base asset: the trades of a minute add up to that
//     minute's candle volume. 24 h volume (dayBaseVlm) counts a trade once.
//   - fundingHistory answers oldest first, at most 500 rows a page, and
//     predictedFundings states an interval of 1 h for every listed contract.
//   - A coin the venue does not know ("btc" in lower case among them) closes the
//     connection that asked for it, with no error frame, which stops the books of
//     every contract on it. A delisted coin is accepted and sends nothing.
//   - Within a minute of subscribing, 162 of 177 contracts had a book in one run
//     and all 177 in another.
//
// The request weights that the budgets of the API and the collector are stated
// against are the venue's published ones, and have not been measured.
//
// The private side:
//
//   - Actions are signed here and CCXT only carries them (act, in signing.go, says
//     why). Reads are public requests about the main wallet's address, so a key
//     that does not belong to the account shows only when it signs.
//   - A market order is a limit order, 5 % past the best price, that is cancelled
//     for what it does not take at once. The venue refuses one worth less than 10
//     USDC.
//   - The venue has no error codes, only text (refusal, orderError).
//   - An account's money is its perpetual balance, or, where the account keeps one
//     balance for spot and perpetuals, its spot USDC (oneBalance). A mode that is
//     not known is an error.
//   - Fills are the venue's userFillsByTime, which reaches back 10,000 of them, and
//     the ledger is made of those, the funding and the transfers (ledger.go), as
//     the venue has no list of all three.
//
// Seen on public accounts, not on one of Gembo's (2026-12-29): the shape of every
// read, the position stream, and that a withdrawal costs its fee on top. Written
// from the venue's documentation alone: what an order, a leverage and a margin
// change are answered with. Not known: the text for a client order ID used before,
// the mark on an auto-deleveraged fill (its direction is assumed to say so), and
// whether a reduce-only order under 10 USDC is taken.
//
// What it cannot see:
//
//   - Builder-deployed (HIP-3) dexes, TradFi among them: they are not loaded.
//   - What a contract is priced in. No reply states it, so HYPE and PURR are
//     listed as the venue's documentation gives them: another contract priced in
//     USDC would be taken for a USDT one.
//   - A contract's asset class and trading status. The venue states neither: a
//     contract of the main dex is taken to be crypto, and one that is not marked
//     isDelisted to be trading (ccxtutil.AssetClassOf, TradingStatusOf). A
//     pre-launch contract ("hyperp") carries no marker that is read here.
//   - The change over 24 h, which is not served (ccxtutil.HasChange24h), and the
//     24 h high and low, which the venue does not state.
//   - A book deeper than the 20 levels a side the venue returns. On BTC and ETH
//     they reach about 0.04 % and 0.12 % from the best price.
package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/agentwallet"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	exchangeID         = "hyperliquid"
	fundingPollDefault = 60 * time.Second
	marketsPollDefault = 60 * time.Second
	tickersPollDefault = 10 * time.Second
	maxBackoff         = 60 * time.Second

	// swapType is CCXT's type for a perpetual.
	swapType = "swap"
	// predictedVenue names Hyperliquid's own entry of predictedFundings, which
	// states other venues' rates too.
	predictedVenue = "HlPerp"
)

// fundingAPI is what a funding poll calls.
type fundingAPI interface {
	FetchFundingRates(options ...ccxt.FetchFundingRatesOptions) (ccxt.FundingRates, error)
}

// infoAPI is the venue's info endpoint, which every request without a key of its
// own goes to.
type infoAPI interface {
	PublicPostInfo(args ...any) <-chan ccxt.AsyncResult[any]
}

// Client is the Hyperliquid exchange adapter.
type Client struct {
	api     *ccxtpro.Hyperliquid // REST; no WebSocket is opened through it
	markets ccxtutil.MarketLoader
	coins   coinIndex
	funding fundingAPI // api, except in tests
	info    infoAPI    // api, except in tests
	logger  *slog.Logger

	fundingPollInterval time.Duration
	marketsPollInterval time.Duration
	tickersPollInterval time.Duration
	historyPage         int                                        // rows of a page of funding history; smaller in tests
	history             ccxtutil.ContractAPI[*ccxtpro.Hyperliquid] // the instance funding history is read with
	depthAPI            ccxtutil.ContractAPI[*ccxtpro.Hyperliquid] // and the one order books are read with

	wsTiming wsfeed.Timing // zero: the defaults, except in tests

	// The credential of the private calls (credential.go). agent is the API
	// wallet's address, and empty if there is no usable credential.
	account  string
	agentKey string
	agent    string
	// positionStats counts the sessions of the position stream (issue #68).
	positionStats wsfeed.Stats

	// The book stream (bookstream.go).
	bookURL  string        // the stream's address; a fake of it in tests
	bookPing time.Duration // between pings
	bookPace time.Duration // between subscription requests
	bookRaw  bool          // keep each frame as its book's Info, for a recording

	configure func(*ccxtpro.Hyperliquid) // applied to every new instance, in tests
}

// New creates a new Hyperliquid client.
func New(logger *slog.Logger, opts ...Option) *Client {
	c := &Client{
		logger:              logger.With("exchange", exchangeID),
		fundingPollInterval: fundingPollDefault,
		marketsPollInterval: marketsPollDefault,
		tickersPollInterval: tickersPollDefault,
		historyPage:         historyPageMax,
		bookURL:             bookStreamURL,
		bookPing:            bookPingDefault,
		bookPace:            bookPaceDefault,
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
	c.info = c.api

	return c
}

// newAPI builds a CCXT Hyperliquid instance from the client's configuration.
// Left alone it loads the spot markets and the builder-deployed dexes too.
func (c *Client) newAPI() *ccxtpro.Hyperliquid {
	config := map[string]interface{}{
		"options": map[string]any{
			"defaultType": swapType,
			"fetchMarkets": map[string]any{
				"types": []any{swapType},
			},
		},
	}
	if c.agent != "" {
		// Whose positions its stream is about. It gets no key: see signing.go.
		config["walletAddress"] = strings.ToLower(c.account)
	}
	api := ccxtpro.NewHyperliquid(config)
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
// domain.Market. A market's native id is the venue's name of the coin, which its
// requests take; CCXT's id is the contract's index.
func (c *Client) Markets(ctx context.Context) ([]domain.Market, error) {
	raw, err := c.api.FetchMarkets()
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch markets: %w", err)
	}

	markets := make([]domain.Market, 0, len(raw))
	listed := make([]ccxt.MarketInterface, 0, len(raw))
	now := time.Now().UTC()
	for _, m := range raw {
		if ccxtutil.DerefString(m.Type) != swapType {
			continue
		}
		listed = append(listed, m)
		markets = append(markets, mapMarket(m, now))
	}
	if len(listed) > 0 {
		c.coins.replace(listed)
	}
	return markets, nil
}

// loadMarkets is the CCXT instance's LoadMarkets, which also notes the coin of
// each contract it loads.
func (c *Client) loadMarkets(params ...any) (map[string]ccxt.MarketInterface, error) {
	markets, err := c.api.LoadMarkets(params...)
	for _, m := range markets {
		c.coins.add(m)
	}
	return markets, err
}

// Tickers starts two sources and merges them into a single stream: the top of
// book of every contract from its bbo subscription (bookstream.go), and the price
// and volume of every contract from a REST poll. Neither alone is a quote: the
// poll has no bid or ask, and the stream no price. A symbol is not published
// until its book has arrived. A delisted contract has neither.
//
// The returned channel is closed when ctx is cancelled.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("hyperliquid: no symbols provided for ticker subscription")
	}

	c.logger.Info("subscribing to tickers (REST price poll, bbo book stream)",
		"symbols", len(symbols), "poll_interval", c.tickersPollInterval)

	ch := make(chan domain.Ticker, 256)
	priceCh := make(chan []ccxt.Ticker, 4)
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

// pollPrices reads the price list every tickersPollInterval until ctx is
// cancelled. A failed read is logged and waits for the next.
func (c *Client) pollPrices(ctx context.Context, out chan<- []ccxt.Ticker) {
	if !c.markets.Wait(ctx, c.logger, c.loadMarkets) {
		return
	}
	timer := time.NewTicker(c.tickersPollInterval)
	defer timer.Stop()
	for {
		tickers, err := ccxtutil.WatchWithContext(ctx, c.fetchPrices)
		switch {
		case err == nil:
			select {
			case out <- tickers:
			case <-ctx.Done():
				return
			}
		case ctx.Err() != nil:
			return
		case retryable(err):
			c.logger.Warn("fetch prices error", "error", err)
		default:
			c.logger.Error("fetch prices fatal error", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// errUnreadable marks a reply that does not read as the venue documents it.
// Asking again would get the same, so it is not retried.
var errUnreadable = fmt.Errorf("unreadable reply: %w", base.ErrUnreadableReply)

// retryable reports whether asking again could end otherwise: a transient
// failure of the request. Unlike ccxtutil.IsRetryable it looks through the
// wrapping of an error.
func retryable(err error) bool {
	if errors.Is(err, errUnreadable) {
		return false
	}
	var ccxtErr *ccxt.Error
	if errors.As(err, &ccxtErr) {
		return ccxtutil.IsRetryable(ccxtErr)
	}
	return ccxtutil.IsRetryable(err)
}

// postInfo sends one request of the info endpoint and decodes its reply into out.
func (c *Client) postInfo(requestType string, out any) error {
	return c.postInfoWith(requestType, nil, out)
}

// postInfoWith is postInfo for a request that has fields besides its type.
func (c *Client) postInfoWith(requestType string, fields map[string]any, out any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panic: %v", requestType, r)
		}
	}()
	request := map[string]any{"type": requestType}
	maps.Copy(request, fields)
	reply := <-c.info.PublicPostInfo(request)
	if reply.Err != nil {
		return fmt.Errorf("%s: %w", requestType, reply.Err)
	}
	// CCXT gives the reply as generic maps; it is read back into types.
	raw, err := json.Marshal(reply.Value)
	if err != nil {
		return fmt.Errorf("%s: %w", requestType, err)
	}
	if string(raw) == "null" {
		// It would decode as a reply that holds nothing.
		return fmt.Errorf("%s: %w: it is empty", requestType, errUnreadable)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: %w: %w", requestType, errUnreadable, err)
	}
	return nil
}

// fetchPrices reads the price list of every contract: metaAndAssetCtxs, whose
// reply is the list of contracts and, in the same order, the state of each. Its
// impact prices, which CCXT's FetchTickers gives as bid and ask, are not a top of
// book and are not read.
func (c *Client) fetchPrices() ([]ccxt.Ticker, error) {
	var reply []json.RawMessage
	if err := c.postInfo("metaAndAssetCtxs", &reply); err != nil {
		return nil, fmt.Errorf("hyperliquid: %w", err)
	}
	if len(reply) != 2 {
		return nil, fmt.Errorf("hyperliquid metaAndAssetCtxs: %w: %d parts, want 2", errUnreadable, len(reply))
	}
	var meta struct {
		Universe []struct {
			Name string `json:"name"`
		} `json:"universe"`
	}
	if err := json.Unmarshal(reply[0], &meta); err != nil {
		return nil, fmt.Errorf("hyperliquid metaAndAssetCtxs: %w: universe: %w", errUnreadable, err)
	}
	var contexts []map[string]any
	if err := json.Unmarshal(reply[1], &contexts); err != nil {
		return nil, fmt.Errorf("hyperliquid metaAndAssetCtxs: %w: contexts: %w", errUnreadable, err)
	}
	if len(contexts) != len(meta.Universe) {
		// They are matched by position, so a reply of two lengths cannot be read.
		return nil, fmt.Errorf("hyperliquid metaAndAssetCtxs: %w: %d contracts and %d contexts", errUnreadable, len(meta.Universe), len(contexts))
	}

	tickers := make([]ccxt.Ticker, 0, len(contexts))
	for i, contract := range meta.Universe {
		symbol, listed := c.coins.symbolOf(contract.Name)
		if !listed {
			continue
		}
		if t, ok := parsePrice(symbol, contexts[i]); ok {
			tickers = append(tickers, t)
		}
	}
	return tickers, nil
}

// parsePrice is one contract's context as a CCXT ticker: the middle of the book,
// or the mark price where it states none, and the 24 h volume in the base asset.
func parsePrice(symbol string, context map[string]any) (ccxt.Ticker, bool) {
	number := func(key string) *float64 {
		s, ok := context[key].(string)
		if !ok {
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || v <= 0 {
			return nil
		}
		return &v
	}
	price := number("midPx")
	if price == nil {
		price = number("markPx")
	}
	if price == nil {
		return ccxt.Ticker{}, false
	}
	return ccxt.Ticker{Symbol: &symbol, Last: price, BaseVolume: number("dayBaseVlm"), Info: context}, true
}

// watchBooks keeps the connection to the book stream until ctx is cancelled,
// which wsfeed replaces when it fails, goes quiet or stalls.
//
// Each connection asks again which contracts are listed. The venue closes a
// connection, without a word, on a coin it does not know, so a coin that has
// left its list and was still asked for would stop every contract's book.
func (c *Client) watchBooks(ctx context.Context, symbols []string, out chan<- []bookUpdate) {
	if !c.markets.Wait(ctx, c.logger, c.loadMarkets) {
		return
	}
	if len(c.listedCoins(symbols)) == 0 {
		return
	}
	wsfeed.Run(ctx, c.logger, c.wsTiming, func() wsfeed.Session {
		return c.openBookSession(c.listedCoins(symbols), out)
	})
}

// listedCoins is the venue's name of each of symbols that is listed, by symbol.
// A delisted or unknown contract has no book to subscribe to.
func (c *Client) listedCoins(symbols []string) map[string]string {
	coins := make(map[string]string, len(symbols))
	for _, symbol := range symbols {
		coin, listed := c.coins.coinOf(symbol)
		if !listed {
			c.logger.Debug("contract is not listed, so its book is not read", "symbol", symbol)
			continue
		}
		coins[symbol] = coin
	}
	return coins
}

// openBookSession starts a connection to the book stream and returns it as a
// wsfeed session. Its one stream hands on the newest book of each contract that
// has changed since the last.
func (c *Client) openBookSession(coins map[string]string, out chan<- []bookUpdate) wsfeed.Session {
	conn := newBookConn(c.logger, c.bookURL, coins)
	conn.ping, conn.pace, conn.keepRaw = c.bookPing, c.bookPace, c.bookRaw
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
	priceCh <-chan []ccxt.Ticker,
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
				// The book is named by Gembo's symbol, the market list by CCXT's.
				venue, _ := ccxtutil.VenueSymbol(exchangeID, ccxtutil.DerefString(u.book.Symbol))
				dt := mapBidAsk(u.book, u.at, c.markets.ContractSize(venue))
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
			for _, t := range prices {
				dt := mapTicker(t, now)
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

// FundingRates periodically polls Hyperliquid for perpetual funding rates and
// emits each rate to the returned channel.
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
	// retry waits and reports whether err is worth asking again about.
	retry := func(err error) bool {
		if !retryable(err) {
			return false
		}
		c.logger.Warn("fetch funding error, retrying", "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = ccxtutil.NextBackoff(backoff, maxBackoff)
		return true
	}
	for {
		if ctx.Err() != nil {
			return
		}

		rates, err := c.fetchFundingRatesRecovered()
		if err != nil {
			if retry(err) {
				continue
			}
			c.logger.Error("fetch funding rates fatal error", "error", err)
			return
		}

		schedules, err := c.fetchFundingSchedules()
		if err != nil {
			// Emitting now would replace every stored row with one of unknown
			// interval, so a transient failure is retried. The stored rows age
			// meanwhile and the staleness rules judge them.
			if retry(err) {
				continue
			}
			c.logger.Error("fetch predicted funding fatal error, intervals are unknown for this poll", "error", err)
		}

		now := time.Now().UTC()
		for _, fr := range rates.FundingRates {
			symbol, coin, listed := c.coins.listed(ccxtutil.DerefString(fr.Symbol))
			if !listed {
				// A delisted contract pays nothing.
				continue
			}
			fr.Symbol = &symbol
			dfr := mapFundingRate(withSchedule(fr, schedules[coin], now), now)
			select {
			case ch <- dfr:
			case <-ctx.Done():
				return
			}
		}
		return
	}
}

// fetchFundingRatesRecovered is FetchFundingRates with a panic of CCXT's turned
// into an error.
func (c *Client) fetchFundingRatesRecovered() (result ccxt.FundingRates, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("hyperliquid FetchFundingRates panic: %v", r)
		}
	}()
	return c.funding.FetchFundingRates()
}

// fundingSchedule is when a contract pays, as predictedFundings states it for
// Hyperliquid. A zero field is one the venue did not state.
type fundingSchedule struct {
	NextFundingTime int64 `json:"nextFundingTime"` // ms
	IntervalHours   int   `json:"fundingIntervalHours"`
}

// fetchFundingSchedules reads predictedFundings, keyed by coin. Its reply is a
// list of [coin, [[venue, data or null], ...]].
func (c *Client) fetchFundingSchedules() (map[string]fundingSchedule, error) {
	var reply [][]json.RawMessage
	if err := c.postInfo("predictedFundings", &reply); err != nil {
		return nil, fmt.Errorf("hyperliquid: %w", err)
	}
	schedules := make(map[string]fundingSchedule, len(reply))
	for _, row := range reply {
		coin, venues, err := decodePair[[][]json.RawMessage](row)
		if err != nil {
			return nil, fmt.Errorf("hyperliquid predictedFundings: %w: %w", errUnreadable, err)
		}
		for _, entry := range venues {
			venue, data, err := decodePair[*fundingSchedule](entry)
			if err != nil {
				return nil, fmt.Errorf("hyperliquid predictedFundings of %s: %w: %w", coin, errUnreadable, err)
			}
			if venue == predictedVenue && data != nil {
				schedules[coin] = *data
			}
		}
	}
	return schedules, nil
}

// decodePair reads a [name, value] array.
func decodePair[T any](pair []json.RawMessage) (name string, value T, err error) {
	if len(pair) != 2 {
		return "", value, errors.New("a pair does not have 2 elements")
	}
	if err := json.Unmarshal(pair[0], &name); err != nil {
		return "", value, fmt.Errorf("decode name: %w", err)
	}
	if err := json.Unmarshal(pair[1], &value); err != nil {
		return "", value, fmt.Errorf("decode value of %s: %w", name, err)
	}
	return name, value, nil
}

// coinIndex is the venue's name of each listed contract, by Gembo's symbol and
// back, as the market reads stated them. A contract that is delisted is not in
// it.
type coinIndex struct {
	mu      sync.RWMutex
	coins   map[string]string // by symbol
	symbols map[string]string // by coin
	names   map[string]string // symbol, by CCXT's
}

// replace takes markets as the venue's whole list, so that a contract no longer
// in it is forgotten. A reader sees the old index or the new, never a part.
func (i *coinIndex) replace(markets []ccxt.MarketInterface) {
	var next coinIndex
	for _, m := range markets {
		next.add(m)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.coins, i.symbols, i.names = next.coins, next.symbols, next.names
}

// add notes m's coin, or forgets it when m is not listed.
func (i *coinIndex) add(m ccxt.MarketInterface) {
	venue, coin := ccxtutil.DerefString(m.Symbol), ccxtutil.DerefString(m.BaseName)
	if venue == "" || coin == "" {
		return
	}
	symbol := ccxtutil.SharedSymbol(exchangeID, m)
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.coins == nil {
		i.coins, i.symbols, i.names = make(map[string]string), make(map[string]string), make(map[string]string)
	}
	if m.Active != nil && !*m.Active {
		delete(i.coins, symbol)
		delete(i.symbols, coin)
		delete(i.names, venue)
		return
	}
	i.coins[symbol], i.symbols[coin], i.names[venue] = coin, symbol, symbol
}

// listed is the symbol and coin of the contract CCXT calls venue.
func (i *coinIndex) listed(venue string) (symbol, coin string, ok bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	symbol, ok = i.names[venue]
	return symbol, i.coins[symbol], ok
}

func (i *coinIndex) coinOf(symbol string) (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	coin, ok := i.coins[symbol]
	return coin, ok
}

func (i *coinIndex) symbolOf(coin string) (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	symbol, ok := i.symbols[coin]
	return symbol, ok
}
