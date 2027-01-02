// Package adminapi is the API of Gembo's staff (issue #398): halting and
// resuming the whole platform, the message users are told, the record of every
// halt, the order guard's totals over all users, and deleting the market data
// Gembo keeps. It is a program of its own (cmd/admin-api), apart from the private
// API of users and the public API of anyone, with a signing key and a sign-in of
// its own. It takes bearer tokens alone, never a browser's cookie, and it reaches
// no venue and holds no exchange key. Its client is gembo-admin (issue #401).
package adminapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/store"
)

// Name is what the API calls itself in its health reply, which is how its client
// knows it from the private API before it sends a password.
const Name = "admin"

// Users is what admin-api reads of the accounts.
type Users interface {
	GetUserByEmail(ctx context.Context, email string) (*domain.User, error)
	GetUserByID(ctx context.Context, id string) (*domain.User, error)
}

// Handler serves the routes of the admin API.
type Handler struct {
	mux      http.Handler // built from routes()
	users    Users
	halts    store.PlatformHaltStore
	totals   Totals
	denylist store.TokenDenylist
	market   MarketData
	secret   string
	tokenTTL time.Duration
	// environment is the GEMBO_ENV this API runs in; prod when none was given.
	environment config.Env
	now         func() time.Time
}

// Option configures a Handler.
type Option func(*Handler)

// WithJWTSecret sets the key the admin API signs and verifies its tokens with,
// its own (config auth.admin_jwt_secret).
func WithJWTSecret(secret string) Option { return func(h *Handler) { h.secret = secret } }

// WithTokenTTL sets how long a token lasts. The denylist of ended tokens is the
// private API's too, so the two use one length (config auth.token_ttl).
func WithTokenTTL(ttl time.Duration) Option { return func(h *Handler) { h.tokenTTL = ttl } }

// WithEnvironment sets the environment health says it is.
func WithEnvironment(env config.Env) Option { return func(h *Handler) { h.environment = env } }

// WithClock replaces the clock, for a test.
func WithClock(now func() time.Time) Option { return func(h *Handler) { h.now = now } }

// New returns the admin API over the users, the halt, the order guard's totals,
// the list of ended tokens and the market data. Each is required.
func New(users Users, halts store.PlatformHaltStore, totals Totals, denylist store.TokenDenylist, market MarketData, opts ...Option) (*Handler, error) {
	if users == nil || halts == nil || denylist == nil || market == nil {
		return nil, errors.New("admin api: the users, the halt store, the token denylist and the market data are all required")
	}
	if totals.Records == nil || totals.Positions == nil || totals.Prices == nil {
		return nil, errors.New("admin api: the order guard's records, the positions and the prices are all required")
	}
	h := &Handler{
		users: users, halts: halts, totals: totals, denylist: denylist, market: market,
		tokenTTL: 24 * time.Hour, environment: config.EnvProd, now: time.Now,
	}
	for _, o := range opts {
		o(h)
	}
	if h.secret == "" {
		return nil, errors.New("admin api: no signing key")
	}
	if h.tokenTTL <= 0 {
		return nil, errors.New("admin api: the token lifetime must be more than 0")
	}
	mux := http.NewServeMux()
	for _, r := range h.routes() {
		mux.HandleFunc(r.pattern, r.handler)
	}
	h.mux = mux
	return h, nil
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// route is one endpoint of the admin API.
type route struct {
	pattern string
	handler http.HandlerFunc
	access  access
}

// access is who a route is served to.
type access int

const (
	forStaff  access = iota // a token of this API, of a user who is staff now
	forAnyone               // no token
	// forTokens is a token of this API, whether or not its user is still staff:
	// ending a token is never refused to whoever holds it.
	forTokens
)

// routes is every endpoint the admin API serves: New builds its mux from this
// table and nothing else. TestTheRouteList holds it. Each has its gembo-admin
// command, and none is the browser's.
func (h *Handler) routes() []route {
	public := func(pattern string, handler http.HandlerFunc) route {
		return route{pattern: pattern, handler: handler, access: forAnyone}
	}
	signedIn := func(pattern string, handler http.HandlerFunc) route {
		return route{pattern: pattern, handler: h.requireToken(handler), access: forTokens}
	}
	staff := func(pattern string, handler http.HandlerFunc) route {
		return route{pattern: pattern, handler: h.requireStaff(handler), access: forStaff}
	}
	return []route{
		public("GET /v1/health", h.handleHealth),
		public("POST /v1/auth/login", h.handleLogin),

		signedIn("POST /v1/auth/logout", h.handleLogout),
		signedIn("POST /v1/auth/logout-all", h.handleLogoutAll),

		staff("GET /v1/account", h.handleAccount),

		// The order guard's totals over all users.
		staff("GET /v1/order-guard", h.handleGetTotals),

		// The platform halt.
		staff("GET /v1/order-guard/halt", h.handleGetHalt),
		staff("POST /v1/order-guard/halt", h.handleHalt),
		staff("PATCH /v1/order-guard/halt", h.handleChangeHalt),
		staff("POST /v1/order-guard/resume", h.handleResume),
		staff("GET /v1/order-guard/halts", h.handleListHalts),

		// The market data in Redis.
		staff("DELETE /v1/flush", h.handleFlush),
	}
}

// HealthView is what health serves.
type HealthView struct {
	Status      string     `json:"status"`
	API         string     `json:"api"`
	Environment config.Env `json:"environment"`
}

func (h *Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	envelope.OK(w, HealthView{Status: "ok", API: Name, Environment: h.environment})
}
