// Package publicapi serves Gembo's market data to anyone, with no account
// (issue #393): the venues, their contracts, tickers and funding rates, the
// opportunities, the two simulations and the live feed of a pair. The handlers
// are internal/pkg/marketapi's, which the private API mounts too, so that there
// is one copy of them.
//
// It has no path to an account, a key, an order or Postgres, and sends nothing
// to an exchange: it reads what the collectors and arbitrage-worker keep in its
// own Redis and links no code that could do more (cmd/public-api's deps_test.go
// holds that). Its route list is short, read-only, and held by a test. The two
// POST routes compute a simulation and change nothing.
//
// It has no order books, so a simulation takes each leg's best bid and ask as
// holding the whole size and says best_prices_only.
//
// Anyone can reach it, so each client address is held to a rate and to a number
// of open feeds (limits.go).
package publicapi

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
)

// Store is all that public-api reads: the market data and what is stored of the
// funding history. internal/store/redismarket implements it.
type Store interface {
	marketapi.Store
	marketapi.FundingHistory
}

// What one request costs of a client's rate. Reading a whole list is reading,
// encoding and sending megabytes, so it costs more than one thing does.
const (
	costOne  = 1  // one thing, or a symbol's opportunities
	costList = 3  // one venue's contracts, tickers or funding rates
	costAll  = 10 // every opportunity, or every ticker
)

const (
	// maxBody is the most of a request's body that is read: a simulation's is a
	// few hundred bytes.
	maxBody = 16 << 10
	// resubscribeInterval is the least time between two subscriptions of a feed.
	resubscribeInterval = 500 * time.Millisecond
	// maxWholeReads is how many whole lists are read and encoded at once, so
	// that many clients asking together cannot take all the memory.
	maxWholeReads = 8
	// wholeReadWait is how long a request for a whole list waits for its turn.
	wholeReadWait = 2 * time.Second
)

// Handler serves the public routes.
type Handler struct {
	market      *marketapi.Handlers
	mux         *http.ServeMux
	costs       map[string]func(*http.Request) int // by the route's pattern
	environment config.Env
	webOrigins  map[string]bool

	proxies []netip.Prefix
	rate    *rateLimiter
	sockets *socketLimiter
	whole   chan struct{} // a slot for each whole list being made
}

// Option sets one thing of a Handler.
type Option func(*options)

type options struct {
	venues      []string
	environment config.Env
	webOrigins  []string
	quality     domain.QualityPolicy
	updates     *goredis.Client
	limits      Limits
	now         func() time.Time
}

// WithVenues names the venues served: a request about any other is answered as
// not found, and no opportunity with a leg elsewhere is served. Without it there
// are none.
func WithVenues(ids ...string) Option {
	return func(o *options) { o.venues = ids }
}

// WithEnvironment sets what health says the API runs in; prod without it.
func WithEnvironment(env config.Env) Option {
	return func(o *options) { o.environment = env }
}

// WithWebOrigins names the origins of pages, besides this API's own host, that
// may open the live feed.
func WithWebOrigins(origins ...string) Option {
	return func(o *options) { o.webOrigins = origins }
}

// WithQualityPolicy sets the thresholds used to flag stale or invalid quotes.
func WithQualityPolicy(p domain.QualityPolicy) Option {
	return func(o *options) { o.quality = p }
}

// WithUpdates sets the Redis that the opportunities are published on, which the
// live feed of a pair needs.
func WithUpdates(rc *goredis.Client) Option {
	return func(o *options) { o.updates = rc }
}

// WithLimits sets the limits; without it each is its default.
func WithLimits(l Limits) Option {
	return func(o *options) { o.limits = l }
}

// New makes the handler of the public routes, which reads st.
func New(st Store, opts ...Option) (*Handler, error) {
	o := options{environment: config.EnvProd, quality: domain.DefaultQualityPolicy(), now: time.Now}
	for _, opt := range opts {
		opt(&o)
	}
	limits, err := o.limits.withDefaults()
	if err != nil {
		return nil, err
	}

	venues := slices.Clone(o.venues)
	slices.Sort(venues)
	h := &Handler{
		environment: o.environment,
		webOrigins:  map[string]bool{},
		proxies:     limits.TrustedProxies,
		rate:        newRateLimiter(limits.RequestsPerMinute, limits.Burst, o.now),
		sockets:     newSocketLimiter(limits.SocketsPerAddress, limits.MaxSockets),
		whole:       make(chan struct{}, maxWholeReads),
		mux:         http.NewServeMux(),
		costs:       map[string]func(*http.Request) int{},
	}
	for _, origin := range o.webOrigins {
		h.webOrigins[origin] = true
	}
	h.market = marketapi.New(venues, st,
		marketapi.WithListedVenuesOnly(),
		marketapi.WithQuality(o.quality),
		marketapi.WithFundingHistory(st),
		marketapi.WithFeed(marketapi.Feed{
			Updates: o.updates, CheckOrigin: h.checkOrigin, MinResubscribe: resubscribeInterval,
		}),
	)
	for _, r := range h.routes() {
		h.mux.HandleFunc(r.pattern, r.handler)
		h.costs[r.pattern] = r.cost
	}
	return h, nil
}

// route is one endpoint. Every route is public.
type route struct {
	pattern string // as http.ServeMux takes it
	cost    func(*http.Request) int
	handler http.HandlerFunc
}

// routes is every endpoint public-api serves: New builds its mux from this table
// and nothing else, and TestTheRouteList holds the list. It is for reading the
// markets; a route that reads an account, changes something or asks an exchange
// for something is the private API's.
func (h *Handler) routes() []route {
	cost := func(n int) func(*http.Request) int {
		return func(*http.Request) int { return n }
	}
	one, list, all := cost(costOne), cost(costList), cost(costAll)
	market := func(serve func(*marketapi.Handlers, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { serve(h.market, w, r) }
	}
	return []route{
		{"GET /v1/health", one, h.health},
		{"GET /v1/exchanges", one, market((*marketapi.Handlers).ListExchanges)},
		{"GET /v1/tickers", all, market((*marketapi.Handlers).ListAllTickers)},
		{"GET /v1/exchanges/{exchange}/markets", list, market((*marketapi.Handlers).ListMarkets)},
		{"GET /v1/exchanges/{exchange}/markets/{symbol}", one, market((*marketapi.Handlers).GetMarket)},
		{"GET /v1/exchanges/{exchange}/tickers", list, market((*marketapi.Handlers).ListTickers)},
		{"GET /v1/exchanges/{exchange}/tickers/{symbol}", one, market((*marketapi.Handlers).GetTicker)},
		{"GET /v1/exchanges/{exchange}/funding-rates", list, market((*marketapi.Handlers).ListFundingRates)},
		{"GET /v1/exchanges/{exchange}/funding-rates/{symbol}", one, market((*marketapi.Handlers).GetFundingRate)},
		{"GET /v1/arbitrage/funding", opportunityCost, market((*marketapi.Handlers).ListFundingArbitrage)},
		{"POST /v1/arbitrage/funding/simulate", one, market((*marketapi.Handlers).SimulateFundingArbitrage)},
		{"GET /v1/arbitrage/spread", opportunityCost, market((*marketapi.Handlers).ListSpreadArbitrage)},
		{"POST /v1/arbitrage/spread/simulate", one, market((*marketapi.Handlers).SimulateSpreadArbitrage)},
		{"GET /v1/arbitrage/ws", one, h.feed},
	}
}

// Routes are the patterns served, as http.ServeMux takes them.
func (h *Handler) Routes() []string {
	var patterns []string
	for _, r := range h.routes() {
		patterns = append(patterns, r.pattern)
	}
	return patterns
}

// opportunityCost is the cost of a read of opportunities: a symbol's are a few
// rows, a page costs by its size, and the list with neither is everything.
func opportunityCost(r *http.Request) int {
	q := r.URL.Query()
	switch {
	case q.Has("symbol"):
		return costOne
	case q.Has("limit"):
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > marketapi.MaxOpportunityPage {
			return costOne // refused before anything is read
		}
		return costOne + n/200
	}
	return costAll
}

// ServeHTTP holds a request to its client's rate, and then serves it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")

	_, pattern := h.mux.Handler(r)
	cost := costOne // a request that is no route's costs what the least does
	if of, ok := h.costs[pattern]; ok {
		cost = of(r)
	}
	if wait, ok := h.rate.take(clientKey(r, h.proxies), cost); !ok {
		retryAfter(w, wait)
		envelope.Fail(w, http.StatusTooManyRequests, "rate_limited",
			fmt.Sprintf("too many requests from this address; try again in %s", wait.Round(100*time.Millisecond)))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if cost >= costAll {
		h.serveWhole(w, r)
		return
	}
	h.mux.ServeHTTP(w, r)
}

// serveWhole serves a whole list when there is a slot for it. The reply is made
// while the slot is held and sent after it is given back, so that a client that
// reads slowly keeps no one else waiting.
func (h *Handler) serveWhole(w http.ResponseWriter, r *http.Request) {
	timer := time.NewTimer(wholeReadWait)
	defer timer.Stop()
	select {
	case h.whole <- struct{}{}:
	case <-r.Context().Done():
		return
	case <-timer.C:
		retryAfter(w, time.Second)
		envelope.Fail(w, http.StatusServiceUnavailable, "busy", "too many whole lists are being read; try again")
		return
	}
	reply := &bufferedReply{header: http.Header{}, status: http.StatusOK}
	func() {
		defer func() { <-h.whole }()
		h.mux.ServeHTTP(reply, r)
	}()
	reply.send(w)
}

// feed serves the live feed of a pair while its client has a socket left.
func (h *Handler) feed(w http.ResponseWriter, r *http.Request) {
	release, err := h.sockets.acquire(clientKey(r, h.proxies))
	switch {
	case err == errTooManyOfAddress:
		envelope.Fail(w, http.StatusTooManyRequests, "too_many_sockets", "too many feeds open from this address")
		return
	case err != nil:
		retryAfter(w, 10*time.Second)
		envelope.Fail(w, http.StatusServiceUnavailable, "busy", "too many feeds are open; try again later")
		return
	}
	defer release()
	h.market.ArbitrageFeed(w, r)
}

// checkOrigin says which pages may open the feed: one of this host, and those of
// the web origins. A request with no Origin is not from a page. There is nothing
// to steal, since no credential is read: it keeps other sites' pages from
// serving their visitors from here.
func (h *Handler) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || h.webOrigins[origin] {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// healthView is what health serves: that the API answers, and where it runs.
type healthView struct {
	Status      string     `json:"status"`
	Environment config.Env `json:"environment"`
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	envelope.OK(w, healthView{Status: "ok", Environment: h.environment})
}
