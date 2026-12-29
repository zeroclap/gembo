// Package replay implements base.Exchange from the raw CCXT responses that the
// integration tests record under internal/exchanges/<name>/testdata/fixtures/
// (issue #5). It is the deterministic half of the public-data e2e (issue #7):
// the real collector, Redis store and API run unchanged, and only the exchange
// network is replaced by recorded data.
//
// Production code never constructs this adapter. The only place that wires it
// into a collector is internal/exchanges/replay_on.go, which is compiled only
// with the e2ereplay build tag. The e2e-public harness also reads a recording
// with it, to check the funding history call in replay mode; it stores and
// serves nothing.
//
// # Fixture directory
//
//	markets.json        map[symbol]ccxt.MarketInterface
//	tickers.json        map[symbol]ccxt.Ticker
//	bids_asks.json      optional: map[symbol]ccxt.Ticker
//	funding_rates.json  map[symbol]ccxt.FundingRate
//	funding_history.json  optional: map[symbol][]ccxt.FundingRateHistory
//	meta.json           optional: {"recorded_at": "<RFC3339>"}
//
// A recording also holds order_book.json, map[symbol]ccxt.OrderBook (issue #175).
// Nothing replays it: internal/pkg/depth's tests read it.
//
// # One stream or two
//
// Bybit's ticker stream carries the whole top of book, so its tickers.json is
// replayed as it is. Binance and Gate deliver prices (WatchTickers) and the top
// of book (WatchBidsAsks) as separate streams and their adapters merge them.
// For those venues the integration tests record the two raw streams as
// tickers.json and bids_asks.json, and replay merges them with the same
// ccxtutil.ApplyTickerUpdate and ApplyBidAskUpdate the adapters use, so the
// merge is exercised too. A venue has either both files covering the same
// symbols or only tickers.json. Replay emits the merged result once per tick,
// with both streams applied.
//
// # Names
//
// A recording holds CCXT's symbols. Where Gembo names a venue's contracts
// otherwise (Hyperliquid's, issue #339), the adapter serves Gembo's names, as
// the live one does (LoadVenueFixtures).
//
// # Drift
//
// A replay re-emits the same bid and ask every time, so nothing in it changes
// but the times. A run that asks how long a change of a quote takes to reach an
// opportunity (issue #249) needs one that changes: WithDrift names symbols whose
// quote is moved up on every other emission and put back on the one between, by
// as much as the width of the book. Nothing else changes, and a symbol that is
// not named is replayed as recorded.
//
// # Time model
//
// Recorded timestamps are in the past by the time they are replayed, so they
// cannot be served as-is without every ticker looking stale. Each emission
// instead re-stamps a fixture relative to "now", preserving the age it had when
// it was recorded:
//
//	emitted source time = now - (recorded_at - recorded source time)
//	emitted next funding = now + (recorded next funding - recorded_at)
//
// where the recorded next funding is FundingTimestamp and, for a parser that
// states only that (CCXT's Aster), NextFundingTimestamp: both are moved, each
// by its own lead.
//
// Settlements of the funding history are moved by one offset, fixed when the
// adapter is made, so that a settlement has the same time on every call:
//
//	emitted settlement time = recorded settlement time + (now - recorded_at)
//
// recorded_at defaults to the newest timestamp in the fixtures (the history is
// not counted: it ends before the rest of a recording), so a clean
// recording replays with its freshest quote at age zero. Setting recorded_at
// later than that models a feed that lagged the local clock: with a
// recorded_at five minutes after the newest timestamp, every ticker replays
// five minutes old, which the e2e must reject. Fields that carry no timestamp
// (nil or zero) are passed through unchanged so a doctored "missing timestamp"
// fixture stays missing.
package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

const (
	marketsFile  = "markets.json"
	tickersFile  = "tickers.json"
	bidsAsksFile = "bids_asks.json"
	fundingFile  = "funding_rates.json"
	historyFile  = "funding_history.json"
	metaFile     = "meta.json"

	defaultTickerInterval  = 200 * time.Millisecond
	defaultFundingInterval = 5 * time.Second
	channelSize            = 256
)

// Meta is the optional meta.json sidecar of a fixture directory.
type Meta struct {
	// RecordedAt is the wall-clock time the snapshot was taken. Zero means
	// "use the newest timestamp found in the fixtures".
	RecordedAt time.Time `json:"recorded_at"`
}

// Fixtures is a decoded fixture directory.
type Fixtures struct {
	Markets map[string]ccxt.MarketInterface
	Tickers map[string]ccxt.Ticker
	// BidsAsks is the venue's separate top-of-book stream, nil for a venue
	// whose Tickers already carry it.
	BidsAsks map[string]ccxt.Ticker
	Funding  map[string]ccxt.FundingRate
	// History holds the funding settlements of each symbol, nil when the
	// recording has none.
	History    map[string][]ccxt.FundingRateHistory
	RecordedAt time.Time // zero when the fixtures carry no timestamps at all
}

// LoadFixtures reads and decodes the fixture directory at dir.
func LoadFixtures(dir string) (*Fixtures, error) {
	fx := &Fixtures{}
	if err := readJSON(filepath.Join(dir, marketsFile), &fx.Markets); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, tickersFile), &fx.Tickers); err != nil {
		return nil, err
	}
	switch err := readJSON(filepath.Join(dir, bidsAsksFile), &fx.BidsAsks); {
	case err == nil:
		if err := fx.checkBidsAsksCoverage(); err != nil {
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, fundingFile), &fx.Funding); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, historyFile), &fx.History); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	var meta Meta
	switch err := readJSON(filepath.Join(dir, metaFile), &meta); {
	case err == nil:
		fx.RecordedAt = meta.RecordedAt
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if fx.RecordedAt.IsZero() {
		fx.RecordedAt = fx.newestTimestamp()
	}
	return fx, nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("replay read %s: %w", path, err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("replay decode %s: %w", path, err)
	}
	return nil
}

// checkBidsAsksCoverage requires the two streams to cover the same symbols. A
// symbol with a price but no book is one a live adapter publishes nothing for,
// and one with a book but no price would replay as the state before the price
// stream delivers: neither is a recording of what the adapter serves.
func (fx *Fixtures) checkBidsAsksCoverage() error {
	for _, s := range sortedKeys(fx.Tickers) {
		if _, ok := fx.BidsAsks[s]; !ok {
			return fmt.Errorf("replay %s has a ticker for %s but no entry in %s", tickersFile, s, bidsAsksFile)
		}
	}
	for _, s := range sortedKeys(fx.BidsAsks) {
		if _, ok := fx.Tickers[s]; !ok {
			return fmt.Errorf("replay %s has an entry for %s but no ticker in %s", bidsAsksFile, s, tickersFile)
		}
	}
	return nil
}

// newestTimestamp is the latest exchange timestamp across tickers, bids/asks
// and funding rates, or the zero time when there is none.
func (fx *Fixtures) newestTimestamp() time.Time {
	var newest int64
	for _, set := range []map[string]ccxt.Ticker{fx.Tickers, fx.BidsAsks} {
		for _, t := range set {
			if t.Timestamp != nil && *t.Timestamp > newest {
				newest = *t.Timestamp
			}
		}
	}
	for _, f := range fx.Funding {
		if f.Timestamp != nil && *f.Timestamp > newest {
			newest = *f.Timestamp
		}
	}
	if newest <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(newest).UTC()
}

// Client is a base.Exchange that replays Fixtures.
type Client struct {
	id     string
	fx     *Fixtures
	logger *slog.Logger

	now             func() time.Time
	tickerInterval  time.Duration
	fundingInterval time.Duration
	historyShift    time.Duration // how far the recorded settlements are moved

	drift   map[string]bool // symbols whose quote moves, see WithDrift
	emitted map[string]int  // how many times each of them was emitted
}

// Option configures a Client.
type Option func(*Client)

// WithClock replaces the clock used to re-stamp fixtures (tests).
func WithClock(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}

// WithTickerInterval sets how often the recorded tickers are re-emitted.
func WithTickerInterval(d time.Duration) Option {
	return func(c *Client) { c.tickerInterval = d }
}

// WithDrift makes the quote of each symbol move on every emission: up by the
// width of its book on every other one, and as recorded on the rest. A quote that
// never changes cannot show how long a change takes to be served.
func WithDrift(symbols ...string) Option {
	return func(c *Client) {
		c.drift = make(map[string]bool, len(symbols))
		for _, s := range symbols {
			c.drift[s] = true
		}
	}
}

// WithFundingInterval sets how often the recorded funding rates are re-emitted.
func WithFundingInterval(d time.Duration) Option {
	return func(c *Client) { c.fundingInterval = d }
}

// rename keys the recording of the venue id by the symbols Gembo gives its
// contracts, which are what the venue's adapter emits. A recording holds CCXT's,
// and only Hyperliquid's differ (ccxtutil.SharedSymbol, issue #339). A market
// keeps what CCXT said of it, since MapMarket names it the same way; the rest
// state their new symbol.
func (fx *Fixtures) rename(id string) {
	names := make(map[string]string)
	for symbol, m := range fx.Markets {
		if name := ccxtutil.SharedSymbol(id, m); name != symbol {
			names[symbol] = name
		}
	}
	if len(names) == 0 {
		return
	}
	fx.Markets = rekey(fx.Markets, names, func(m ccxt.MarketInterface, _ string) ccxt.MarketInterface { return m })
	ticker := func(t ccxt.Ticker, name string) ccxt.Ticker { t.Symbol = &name; return t }
	fx.Tickers = rekey(fx.Tickers, names, ticker)
	fx.BidsAsks = rekey(fx.BidsAsks, names, ticker)
	fx.Funding = rekey(fx.Funding, names, func(f ccxt.FundingRate, name string) ccxt.FundingRate {
		f.Symbol = &name
		return f
	})
	fx.History = rekey(fx.History, names, func(rows []ccxt.FundingRateHistory, name string) []ccxt.FundingRateHistory {
		out := slices.Clone(rows)
		for i := range out {
			out[i].Symbol = &name
		}
		return out
	})
}

// rekey is m with each entry that names states moved to its new name. A nil map
// stays nil: a file the recording does not have.
func rekey[V any](m map[string]V, names map[string]string, renamed func(V, string) V) map[string]V {
	if m == nil {
		return nil
	}
	out := make(map[string]V, len(m))
	for symbol, v := range m {
		if name, ok := names[symbol]; ok {
			symbol, v = name, renamed(v, name)
		}
		out[symbol] = v
	}
	return out
}

// LoadVenueFixtures is LoadFixtures of the venue id's recording, keyed by the
// symbols Gembo gives its contracts.
func LoadVenueFixtures(id, dir string) (*Fixtures, error) {
	fx, err := LoadFixtures(dir)
	if err != nil {
		return nil, err
	}
	fx.rename(id)
	return fx, nil
}

// New loads the fixtures in dir and returns an adapter that reports itself as
// the exchange id (e.g. "bybit"), so stored rows and API routes are identical
// to a live run. Its symbols are those the venue's adapter emits.
func New(logger *slog.Logger, id, dir string, opts ...Option) (*Client, error) {
	fx, err := LoadVenueFixtures(id, dir)
	if err != nil {
		return nil, fmt.Errorf("replay %s load fixtures: %w", id, err)
	}
	c := &Client{
		id:              id,
		fx:              fx,
		logger:          logger.With("exchange", id),
		now:             func() time.Time { return time.Now().UTC() },
		tickerInterval:  defaultTickerInterval,
		fundingInterval: defaultFundingInterval,
	}
	for _, o := range opts {
		o(c)
	}
	if !fx.RecordedAt.IsZero() {
		c.historyShift = c.now().Sub(fx.RecordedAt)
	}
	c.logger.Warn("REPLAY MODE: serving recorded fixtures, NOT live exchange data",
		"dir", dir,
		"recorded_at", fx.RecordedAt,
		"markets", len(fx.Markets),
		"tickers", len(fx.Tickers),
		"bids_asks", len(fx.BidsAsks),
		"funding_rates", len(fx.Funding),
		"funding_histories", len(fx.History),
	)
	return c, nil
}

// ID satisfies base.Exchange.
func (c *Client) ID() string { return c.id }

// Run blocks until ctx is cancelled. There is no connection to keep alive.
func (c *Client) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// Markets returns the recorded markets, ordered by symbol.
func (c *Client) Markets(_ context.Context) ([]domain.Market, error) {
	now := c.now()
	out := make([]domain.Market, 0, len(c.fx.Markets))
	for _, sym := range sortedKeys(c.fx.Markets) {
		out = append(out, ccxtutil.MapMarket(c.fx.Markets[sym], c.id, now))
	}
	return out, nil
}

// Tickers re-emits the recorded tickers for the requested symbols every
// ticker interval until ctx is cancelled. Symbols without a fixture are
// skipped; if none of the requested symbols has one, it is an error, as it
// would be for an exchange that serves none of them.
func (c *Client) Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error) {
	want := make(map[string]struct{}, len(symbols))
	for _, s := range symbols {
		want[s] = struct{}{}
	}
	var syms []string
	for _, s := range sortedKeys(c.fx.Tickers) {
		if _, ok := want[s]; ok {
			syms = append(syms, s)
		}
	}
	if len(syms) == 0 {
		return nil, fmt.Errorf("replay %s: no ticker fixtures for the %d requested symbols", c.id, len(symbols))
	}

	ch := make(chan domain.Ticker, channelSize)
	go func() {
		defer close(ch)
		tick := time.NewTicker(c.tickerInterval)
		defer tick.Stop()
		state := make(map[string]*domain.Ticker, len(syms))
		for {
			now := c.now()
			for _, s := range syms {
				select {
				case ch <- c.tickerAt(state, s, now):
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return ch, nil
}

// FundingRates re-emits the recorded funding rates every funding interval
// until ctx is cancelled.
func (c *Client) FundingRates(ctx context.Context) (<-chan domain.FundingRate, error) {
	syms := sortedKeys(c.fx.Funding)
	ch := make(chan domain.FundingRate, channelSize)
	go func() {
		defer close(ch)
		tick := time.NewTicker(c.fundingInterval)
		defer tick.Stop()
		for {
			now := c.now()
			for _, s := range syms {
				select {
				case ch <- c.fundingAt(s, now):
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return ch, nil
}

// tickerAt maps the fixture for symbol, re-stamped to now. For a venue with a
// separate book stream it merges the two exactly as that venue's adapter does,
// keeping the running state of each symbol in state.
func (c *Client) tickerAt(state map[string]*domain.Ticker, symbol string, now time.Time) domain.Ticker {
	t := c.recordedTickerAt(state, symbol, now)
	if !c.drift[symbol] {
		return t
	}
	if c.emitted == nil {
		c.emitted = make(map[string]int)
	}
	c.emitted[symbol]++
	if c.emitted[symbol]%2 == 0 && t.Bid.IsPositive() && t.Ask.GreaterThan(t.Bid) {
		width := t.Ask.Sub(t.Bid)
		t.Bid, t.Ask = t.Bid.Add(width), t.Ask.Add(width)
	}
	return t
}

// recordedTickerAt is tickerAt as recorded.
func (c *Client) recordedTickerAt(state map[string]*domain.Ticker, symbol string, now time.Time) domain.Ticker {
	raw := c.fx.Tickers[symbol]
	raw.Timestamp = c.restampMillis(raw.Timestamp, now)
	t := ccxtutil.MapTicker(raw, c.id, now)
	// The adapters convert the sizes of the stream that carries the book, with
	// the contract size of the market.
	contractSize := ccxtutil.BaseContractSize(c.fx.Markets[symbol])
	if c.fx.BidsAsks == nil {
		ccxtutil.SetTopOfBook(&t, raw, contractSize)
		return t
	}

	ccxtutil.ApplyTickerUpdate(state, t)
	book := c.fx.BidsAsks[symbol]
	book.Timestamp = c.restampMillis(book.Timestamp, now)
	quote := ccxtutil.MapBidAsk(book, c.id, now)
	ccxtutil.SetTopOfBook(&quote, book, contractSize)
	return *ccxtutil.ApplyBidAskUpdate(state, quote)
}

// fundingAt maps the fixture for symbol, re-stamped to now.
func (c *Client) fundingAt(symbol string, now time.Time) domain.FundingRate {
	return ccxtutil.MapFundingRate(c.fundingRaw(symbol, now), c.id, now)
}

// fundingRaw is the fixture for symbol with its times moved to now.
func (c *Client) fundingRaw(symbol string, now time.Time) ccxt.FundingRate {
	raw := c.fx.Funding[symbol]
	raw.Timestamp = c.restampMillis(raw.Timestamp, now)
	// Both settlement times a parser may state, each by its own lead: the mapper
	// reads FundingTimestamp and, where a parser leaves that empty, as CCXT's
	// Aster does, NextFundingTimestamp. Only one of them moved leaves a recording
	// that goes stale as soon as the settlement it holds has passed.
	raw.FundingTimestamp = c.restampLead(raw.FundingTimestamp, now)
	raw.NextFundingTimestamp = c.restampLead(raw.NextFundingTimestamp, now)
	return raw
}

// restampLead moves a recorded settlement time so that it is as far ahead of now
// as it was ahead of recorded_at. Nil and non-positive times are returned
// unchanged, like restampMillis'.
func (c *Client) restampLead(ts *float64, now time.Time) *float64 {
	if ts == nil || *ts <= 0 || c.fx.RecordedAt.IsZero() {
		return ts
	}
	lead := time.UnixMilli(int64(*ts)).Sub(c.fx.RecordedAt)
	v := float64(now.Add(lead).UnixMilli())
	return &v
}

// restampMillis moves a recorded exchange timestamp so that it is as old
// relative to now as it was relative to recorded_at. Nil and non-positive
// timestamps are returned unchanged.
func (c *Client) restampMillis(ts *int64, now time.Time) *int64 {
	if ts == nil || *ts <= 0 || c.fx.RecordedAt.IsZero() {
		return ts
	}
	age := c.fx.RecordedAt.Sub(time.UnixMilli(*ts))
	v := now.Add(-age).UnixMilli()
	return &v
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
