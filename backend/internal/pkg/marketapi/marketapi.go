// Package marketapi serves what Gembo says of the markets: the venues, their
// contracts, tickers and funding rates, the opportunities, the two simulations
// and the live feed of a pair (issue #393). The private API mounts these
// handlers, and a public API that has no accounts is to mount the same ones, so
// that there is one copy of them.
//
// Nothing here knows a user, an account, a key or an order, and the package
// links none of what does, nor Postgres; deps_test.go holds that. What is
// private about a route is added by whoever mounts it: sign-in around a
// handler, and the session check of an open socket through Feed.Watch.
//
// What a program does not give is said, never made up: without Books a
// simulation uses the best prices only and says so, and without FundingHistory
// what a pair has paid is served as not yet backfilled.
package marketapi

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
)

// Store is the market data the handlers read, and all that they read.
// store.Store implements it, and holds balances and the flush besides, which are
// not for a program that serves the public.
type Store interface {
	GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error)
	ListMarkets(ctx context.Context, exchangeID string) ([]domain.Market, error)
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
	ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error)
	GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error)
	ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error)
	GetArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error)
	ListArbitrage(ctx context.Context, q domain.ArbitrageQuery) (domain.ArbitragePage, error)
}

// FundingHistory reads what market-data-collector stored of contracts' funding
// history (issue #169). The Redis store implements it.
type FundingHistory interface {
	FundingHistories(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.ContractFundingHistory, error)
}

// Books is what the order books add (internal/pkg/marketapi/books): what a size
// would fill at in the books of both legs of a pair. A program without it
// simulates on the best prices, and says so.
type Books interface {
	// Depth walks qty base units in and out of both legs' books. A size of zero
	// reads nothing. The issues say why a cost that needs the books cannot be
	// given. The error is a *Busy when the program's own budget refused the read.
	Depth(ctx context.Context, symbol, longID, shortID string, qty decimal.Decimal) (*domain.PairDepth, []domain.DepthIssue, error)
}

// Busy is a read of a venue's books that the program's own budget refused.
type Busy struct {
	Venue string
	Wait  time.Duration // until the budget has a read again
}

func (e *Busy) Error() string {
	return fmt.Sprintf("too many order book reads of %s; try again in %s", e.Venue, e.Wait.Round(100*time.Millisecond))
}

// WriteBusy answers a request whose books the budget refused.
func WriteBusy(w http.ResponseWriter, e *Busy) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(e.Wait.Seconds()))))
	envelope.Fail(w, http.StatusTooManyRequests, "depth_rate_limited", e.Error())
}

// Handlers are the market handlers. They hold nothing but what they were made
// with, so that making them anew changes nothing.
type Handlers struct {
	venues  []string
	store   Store
	quality domain.QualityPolicy
	books   Books          // nil: simulations use the best prices only
	history FundingHistory // nil reads as nothing stored
	feed    Feed
	// listedOnly keeps the opportunities, the simulations and the feed to the
	// venues of these handlers too.
	listedOnly bool
}

// Option sets one thing of Handlers.
type Option func(*Handlers)

// New makes the handlers of the venues named: a request about the markets,
// tickers or funding rates of any other venue is answered as not found. The
// opportunities, simulations and feed answer with what the store holds, unless
// WithListedVenuesOnly keeps them to these venues too. Which venues there are is
// the caller's to say, so that this package builds no adapter.
func New(venues []string, st Store, opts ...Option) *Handlers {
	if venues == nil {
		venues = []string{}
	}
	h := &Handlers{venues: venues, store: st, quality: domain.DefaultQualityPolicy()}
	for _, o := range opts {
		o(h)
	}
	return h
}

// WithQuality sets the thresholds used to flag stale or invalid quotes.
func WithQuality(p domain.QualityPolicy) Option {
	return func(h *Handlers) { h.quality = p }
}

// WithBooks has the simulations cost a size from both venues' order books.
func WithBooks(b Books) Option {
	return func(h *Handlers) { h.books = b }
}

// WithFundingHistory has the funding simulation say what the pair paid over the
// last 24 hours. Without it that is served as not yet backfilled.
func WithFundingHistory(r FundingHistory) Option {
	return func(h *Handlers) { h.history = r }
}

// WithFeed sets what the live feed of a pair needs. Without it there is none.
func WithFeed(f Feed) Option {
	return func(h *Handlers) { h.feed = f }
}

// WithListedVenuesOnly keeps the opportunities, the simulations and the live
// feed to the venues of these handlers, as the other routes are: an opportunity
// with a leg elsewhere is left out of the lists (a page may then hold fewer rows
// than its limit), is not found by a simulation, and its pair cannot be
// subscribed to. It is for a program that may show some venues and not others.
func WithListedVenuesOnly() Option {
	return func(h *Handlers) { h.listedOnly = true }
}

// serves says whether a pair of venues may be answered about.
func (h *Handlers) serves(a, b string) bool {
	return !h.listedOnly || (slices.Contains(h.venues, a) && slices.Contains(h.venues, b))
}

// venue is the venue the request's path names. ok is false when it is not one of
// these handlers' venues, and the reply has been written.
func (h *Handlers) venue(w http.ResponseWriter, r *http.Request) (id string, ok bool) {
	id = r.PathValue("exchange")
	if !slices.Contains(h.venues, id) {
		envelope.Fail(w, http.StatusNotFound, "not_found", "exchange "+id+" not found")
		return id, false
	}
	return id, true
}

// fail answers a request that could not be served for a reason of the server's.
func fail(w http.ResponseWriter, err error) {
	envelope.Fail(w, http.StatusInternalServerError, "internal", err.Error())
}

// badRequest answers a request that asks for nothing that can be served.
func badRequest(w http.ResponseWriter, message string) {
	envelope.Fail(w, http.StatusBadRequest, "bad_request", message)
}
