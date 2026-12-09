package api

import (
	"net/http"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/store"
)

// Handler wires all API routes onto an http.ServeMux.
type Handler struct {
	mux           *http.ServeMux
	registry      *base.Registry
	store         store.Store
	positionStore store.PositionStore // nil if PostgreSQL is not configured.
	userStore     store.UserStore     // nil if PostgreSQL is not configured.
	redis         *goredis.Client     // for Pub/Sub signaling to the trader process.
	// signals publishes the requests that only position-manager may carry out,
	// and says how many were listening.
	signals    signaler
	guardStore store.OrderGuardStore // nil if PostgreSQL is not configured.
	pnlStore   store.PnLStore        // nil if PostgreSQL is not configured.
	ledger     store.LedgerStore     // nil if PostgreSQL is not configured.
	jwtSecret  string
	tokenTTL   time.Duration
	// denylist holds the tokens that were logged out. Without one no token is
	// accepted: a token that cannot be ended is not one this API issues.
	denylist store.TokenDenylist
	quality  domain.QualityPolicy
	identity arbitrage.IdentityRules // decides whether two venues' contracts are one instrument.
}

// NewHandler creates a Handler and registers all routes.
func NewHandler(registry *base.Registry, st store.Store, opts ...HandlerOption) *Handler {
	h := &Handler{
		mux:      http.NewServeMux(),
		registry: registry,
		store:    st,
		quality:  domain.DefaultQualityPolicy(),
		identity: arbitrage.DefaultIdentityRules(),
	}
	for _, o := range opts {
		o(h)
	}
	h.registerRoutes()
	return h
}

// HandlerOption is a functional option for configuring a Handler.
type HandlerOption func(*Handler)

// WithPositionStore sets the PositionStore for position management endpoints.
func WithPositionStore(ps store.PositionStore) HandlerOption {
	return func(h *Handler) { h.positionStore = ps }
}

// WithUserStore sets the UserStore for authentication.
func WithUserStore(us store.UserStore) HandlerOption {
	return func(h *Handler) { h.userStore = us }
}

// WithRedis sets the Redis client for Pub/Sub signaling.
func WithRedis(rc *goredis.Client) HandlerOption {
	return func(h *Handler) {
		h.redis = rc
		if rc != nil {
			h.signals = rc
		}
	}
}

// WithOrderGuardStore sets the store behind the order guard endpoints.
func WithOrderGuardStore(gs store.OrderGuardStore) HandlerOption {
	return func(h *Handler) { h.guardStore = gs }
}

// WithPnLStore sets the store behind the P&L endpoints.
func WithPnLStore(ps store.PnLStore) HandlerOption {
	return func(h *Handler) { h.pnlStore = ps }
}

// WithLedgerStore sets the store behind the reconciliation endpoints.
func WithLedgerStore(ls store.LedgerStore) HandlerOption {
	return func(h *Handler) { h.ledger = ls }
}

// WithQualityPolicy sets the thresholds used to flag stale or invalid quotes.
func WithQualityPolicy(p domain.QualityPolicy) HandlerOption {
	return func(h *Handler) { h.quality = p }
}

// WithIdentityRules overrides arbitrage.DefaultIdentityRules, the check that a
// position's two legs are the same instrument.
func WithIdentityRules(r arbitrage.IdentityRules) HandlerOption {
	return func(h *Handler) { h.identity = r }
}

// WithJWTSecret sets the HMAC secret used to sign and verify JWT tokens.
// A handler without one accepts no token.
func WithJWTSecret(secret string) HandlerOption {
	return func(h *Handler) { h.jwtSecret = secret }
}

// WithTokenTTL sets the duration a JWT token remains valid.
func WithTokenTTL(ttl time.Duration) HandlerOption {
	return func(h *Handler) { h.tokenTTL = ttl }
}

// WithTokenDenylist sets the list that logout writes to and every authenticated
// request reads (issue #112). A handler without one accepts no token.
func WithTokenDenylist(d store.TokenDenylist) HandlerOption {
	return func(h *Handler) { h.denylist = d }
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// registerRoutes attaches all endpoint handlers.
func (h *Handler) registerRoutes() {
	// Public routes — no authentication required.
	h.mux.HandleFunc("GET /v1/health", h.handleHealth)
	h.mux.HandleFunc("POST /v1/auth/login", h.handleLogin)

	// Protected routes.
	auth := h.requireAuth
	h.mux.HandleFunc("POST /v1/auth/logout", auth(h.handleLogout))
	h.mux.HandleFunc("POST /v1/auth/logout-all", auth(h.handleLogoutAll))
	h.mux.HandleFunc("GET /v1/exchanges", auth(h.handleExchanges))
	h.mux.HandleFunc("GET /v1/balances", auth(h.handleListAllBalances))
	h.mux.HandleFunc("GET /v1/tickers", auth(h.handleListAllTickers))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/markets", auth(h.handleListMarkets))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/markets/{symbol}", auth(h.handleGetMarket))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/balances", auth(h.handleListBalances))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/tickers", auth(h.handleListTickers))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/tickers/{symbol}", auth(h.handleGetTicker))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/funding-rates", auth(h.handleListFundingRates))
	h.mux.HandleFunc("GET /v1/exchanges/{exchange}/funding-rates/{symbol}", auth(h.handleGetFundingRate))
	h.mux.HandleFunc("GET /v1/arbitrage/funding", auth(h.handleListFundingArbitrage))
	h.mux.HandleFunc("POST /v1/arbitrage/funding/simulate", auth(h.handleSimulateFundingArbitrage))
	h.mux.HandleFunc("GET /v1/arbitrage/spread", auth(h.handleListSpreadArbitrage))
	h.mux.HandleFunc("POST /v1/arbitrage/spread/simulate", auth(h.handleSimulateSpreadArbitrage))
	h.mux.HandleFunc("GET /v1/account", auth(h.handleGetAccount))
	h.mux.HandleFunc("GET /v1/account/credentials", auth(h.handleListExchangeCredentials))
	h.mux.HandleFunc("POST /v1/account/credentials", auth(h.handleCreateExchangeCredential))
	h.mux.HandleFunc("PUT /v1/account/credentials/{id}", auth(h.handleUpdateExchangeCredential))
	h.mux.HandleFunc("DELETE /v1/account/credentials/{id}", auth(h.handleDeleteExchangeCredential))
	h.mux.HandleFunc("GET /v1/account/workspaces", auth(h.handleGetWorkspaces))
	h.mux.HandleFunc("PUT /v1/account/workspaces", auth(h.handleSaveWorkspaces))

	// Positions
	h.mux.HandleFunc("POST /v1/positions/preflight-open", auth(h.handlePreflightOpenPosition))
	h.mux.HandleFunc("POST /v1/positions", auth(h.handleCreatePosition))
	h.mux.HandleFunc("GET /v1/positions", auth(h.handleListPositions))
	h.mux.HandleFunc("GET /v1/positions/{id}", auth(h.handleGetPosition))
	h.mux.HandleFunc("POST /v1/positions/{id}/close", auth(h.handleClosePosition))
	h.mux.HandleFunc("POST /v1/positions/{id}/size", auth(h.handleAdjustPositionSize))
	h.mux.HandleFunc("POST /v1/positions/{id}/margin", auth(h.handleTransferMargin))
	h.mux.HandleFunc("DELETE /v1/positions/{id}", auth(h.handleDeletePosition))
	h.mux.HandleFunc("GET /v1/positions/{id}/orders", auth(h.handleListPositionOrders))
	h.mux.HandleFunc("GET /v1/positions/{id}/funding", auth(h.handleListPositionFunding))

	// P&L from the venue fills (issue #69).
	h.mux.HandleFunc("GET /v1/positions/{id}/pnl", auth(h.handleGetPositionPnL))
	h.mux.HandleFunc("GET /v1/pnl/summary", auth(h.handlePnLSummary))
	h.mux.HandleFunc("POST /v1/pnl/recompute", auth(h.handleRecomputePnL))

	// P&L against the venues' own ledgers (issue #70).
	h.mux.HandleFunc("GET /v1/positions/{id}/reconciliation", auth(h.handleGetPositionReconciliation))
	h.mux.HandleFunc("GET /v1/pnl/reconciliation", auth(h.handlePnLReconciliation))

	// Order guard: state, halt and resume (issue #66).
	h.mux.HandleFunc("GET /v1/order-guard", auth(h.handleGetOrderGuard))
	h.mux.HandleFunc("POST /v1/order-guard/halt", auth(h.handleHaltOrderGuard))
	h.mux.HandleFunc("POST /v1/order-guard/resume", auth(h.handleResumeOrderGuard))

	// WebSocket — JWT validated inside the handler via query param or header.
	h.mux.HandleFunc("/v1/arbitrage/ws", auth(h.handleArbitrageWS))

	// Admin
	h.mux.HandleFunc("DELETE /v1/flush", auth(h.handleFlushAll))
}
