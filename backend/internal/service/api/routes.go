package api

import (
	"net/http"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
	"github.com/zeroclap/gembo/internal/pkg/marketapi/books"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
	"github.com/zeroclap/gembo/internal/pkg/webhook"
	"github.com/zeroclap/gembo/internal/store"
)

// Handler serves all API routes.
type Handler struct {
	mux           http.Handler // built from routes()
	registry      *base.Registry
	store         store.Store
	positionStore store.PositionStore // nil if PostgreSQL is not configured.
	dealStore     store.DealStore     // nil if PostgreSQL is not configured.
	// workStore keeps entry and exit orders; nil if PostgreSQL is not configured.
	workStore store.WorkOrderStore
	userStore store.UserStore // nil if PostgreSQL is not configured.
	redis     *goredis.Client // for Pub/Sub signaling to the trader process.
	// signals publishes the requests that only position-manager may carry out,
	// and says how many were listening.
	signals    signaler
	guardStore store.OrderGuardStore // nil if PostgreSQL is not configured.
	// marginStore keeps margin transfers; nil if PostgreSQL is not configured.
	marginStore store.MarginTransferStore
	// marginTopUps keeps each position's opt-in to automatic top-up; nil if
	// PostgreSQL is not configured.
	marginTopUps store.MarginTopUpSettingsStore
	// marginCloses keeps each position's opt-in to being closed before a leg is
	// liquidated; nil if not configured.
	marginCloses store.MarginCloseSettingsStore
	pnlStore     store.PnLStore    // nil if PostgreSQL is not configured.
	ledger       store.LedgerStore // nil if PostgreSQL is not configured.
	// venueAccounts are the accounts at the venues with their read keys and
	// movements, and wallets what was last read of them (issue #374); nil when not
	// configured. inspectKey asks a venue about a key; nil asks none.
	venueAccounts store.VenueAccountStore
	wallets       store.WalletStore
	inspectKey    venueaccounts.Inspect
	// transfers are the moves users declared and their rebalance settings (issue
	// #382); nil when not configured.
	transfers store.TransferStore
	// moveStore keeps what sending a move needs (issue #384); nil when not
	// configured. transferSealer seals a transfer key to wallet-manager; nil
	// stores none.
	moveStore      store.MoveStore
	transferSealer *transferkey.Sealer
	// notifications is each user's inbox; nil if PostgreSQL is not configured.
	notifications store.NotificationStore
	// liquidationLevels are the users' levels of liquidation warnings (issue
	// #360); nil if PostgreSQL is not configured.
	liquidationLevels store.LiquidationLevelStore
	// ruleWarnings are the users' distances at which an entry or exit rule is
	// close (issue #371); nil without PostgreSQL.
	ruleWarnings store.RuleWarningStore
	// channelBox encrypts the addresses of webhooks, and webhookPolicy says
	// which may be added (issue #358); without a box no channel is.
	channelBox    secretBox
	webhookPolicy webhook.Policy
	jwtSecret     string
	tokenTTL      time.Duration
	// environment is the GEMBO_ENV this API runs in, served in health and with
	// the session; prod when none was given. webOrigins are the origins of the
	// browser app that may hold a session (session.go): none, no session.
	environment config.Env
	webOrigins  map[string]bool
	// browserTrading is the browser order switch (browser_switch.go): off, a
	// browser session is refused on every trading route.
	browserTrading bool
	// socketRecheck is how often an open feed asks whether its session stands;
	// zero is socketSessionRecheck. Tests set it.
	socketRecheck time.Duration
	// denylist holds the tokens that were logged out. Without one no token is
	// accepted: a token that cannot be ended is not one this API issues.
	denylist store.TokenDenylist
	quality  domain.QualityPolicy
	// fundingHistory says how far the stored funding history has come; nil
	// leaves it out of health.
	fundingHistory FundingHistoryStatusReader
	// paidHistory is the stored funding history, for what a pair has paid; nil
	// reads as nothing stored.
	paidHistory FundingHistoryReader
	identity    arbitrage.IdentityRules // decides whether two venues' contracts are one instrument.
	// depthReaders overrides the registry's adapters as the readers of order
	// books; bookLimit is the budget those reads are under, and depthWarnImpact
	// the impact above which a preflight warns (issue #176).
	depthReaders    map[string]base.DepthReader
	bookLimit       books.Budget
	depthWarnImpact decimal.Decimal
}

// NewHandler creates a Handler and registers all routes.
func NewHandler(registry *base.Registry, st store.Store, opts ...HandlerOption) *Handler {
	h := &Handler{
		registry:        registry,
		store:           st,
		quality:         domain.DefaultQualityPolicy(),
		identity:        arbitrage.DefaultIdentityRules(),
		depthWarnImpact: domain.DefaultWarnImpactPct,
		environment:     config.EnvProd,
	}
	for _, o := range opts {
		o(h)
	}
	h.mux = newMux(h.routes())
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

// WithVenueAccounts sets the stores behind the accounts, wallets and movements.
func WithVenueAccounts(accounts store.VenueAccountStore, wallets store.WalletStore) HandlerOption {
	return func(h *Handler) { h.venueAccounts, h.wallets = accounts, wallets }
}

// WithKeyInspector sets what asks a venue whose a key is and what it may do. A
// handler without one asks no venue, and says that a key is not checked.
func WithKeyInspector(inspect venueaccounts.Inspect) HandlerOption {
	return func(h *Handler) { h.inspectKey = inspect }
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

// route is one endpoint of the API.
type route struct {
	pattern string // as http.ServeMux takes it
	handler http.HandlerFunc
	public  bool // served without a token
	// trading is set on a route that a browser session may use only with the
	// browser order switch on (browser_switch.go).
	trading bool
}

// routes is every endpoint the API serves: NewHandler builds its mux from this
// table and nothing else. The market routes, onMarket, are served by the handlers
// of internal/pkg/marketapi (market.go). A new route also needs its gembo command and its
// browser entry point (the app in frontend/), or another place on the lists of
// each in route_coverage_test.go (issues #141 and #272). A new route that
// changes something is registered with trading when a browser session may use it
// only with the browser order switch on, and otherwise is named, with why not, in
// writesOutsideTheSwitch (browser_switch_test.go, issue #396).
func (h *Handler) routes() []route {
	public := func(pattern string, handler http.HandlerFunc) route {
		return route{pattern: pattern, handler: handler, public: true}
	}
	auth := func(pattern string, handler http.HandlerFunc) route {
		return route{pattern: pattern, handler: h.requireAuth(handler)}
	}
	// trading is auth for what sends or arms an order, or lets one be sent later:
	// a browser session is refused it while the browser order switch is off
	// (issue #396).
	tradingSaying := func(pattern, refusal string, handler http.HandlerFunc) route {
		return route{pattern: pattern, handler: h.requireAuth(h.requireBrowserTrading(refusal, handler)), trading: true}
	}
	trading := func(pattern string, handler http.HandlerFunc) route {
		return tradingSaying(pattern, msgBrowserTradingOff, handler)
	}

	return []route{
		// Public routes — no authentication required.
		public("GET /v1/health", h.handleHealth),
		public("POST /v1/auth/login", h.handleLogin),
		public("POST /v1/auth/session", h.handleCreateSession),

		// Protected routes.
		auth("GET /v1/auth/session", h.handleGetSession),
		auth("POST /v1/auth/logout", h.handleLogout),
		auth("POST /v1/auth/logout-all", h.handleLogoutAll),
		auth("GET /v1/exchanges", h.onMarket((*marketapi.Handlers).ListExchanges)),
		auth("GET /v1/balances", h.handleListAllBalances),
		auth("GET /v1/tickers", h.onMarket((*marketapi.Handlers).ListAllTickers)),
		auth("GET /v1/exchanges/{exchange}/markets", h.onMarket((*marketapi.Handlers).ListMarkets)),
		auth("GET /v1/exchanges/{exchange}/markets/{symbol}", h.onMarket((*marketapi.Handlers).GetMarket)),
		auth("GET /v1/exchanges/{exchange}/balances", h.handleListBalances),
		auth("GET /v1/exchanges/{exchange}/tickers", h.onMarket((*marketapi.Handlers).ListTickers)),
		auth("GET /v1/exchanges/{exchange}/tickers/{symbol}", h.onMarket((*marketapi.Handlers).GetTicker)),
		auth("GET /v1/exchanges/{exchange}/funding-rates", h.onMarket((*marketapi.Handlers).ListFundingRates)),
		auth("GET /v1/exchanges/{exchange}/funding-rates/{symbol}", h.onMarket((*marketapi.Handlers).GetFundingRate)),
		auth("GET /v1/arbitrage/funding", h.onMarket((*marketapi.Handlers).ListFundingArbitrage)),
		auth("POST /v1/arbitrage/funding/simulate", h.onMarket((*marketapi.Handlers).SimulateFundingArbitrage)),
		auth("GET /v1/arbitrage/spread", h.onMarket((*marketapi.Handlers).ListSpreadArbitrage)),
		auth("POST /v1/arbitrage/spread/simulate", h.onMarket((*marketapi.Handlers).SimulateSpreadArbitrage)),
		auth("GET /v1/account", h.handleGetAccount),
		auth("GET /v1/account/credentials", h.handleListExchangeCredentials),
		auth("POST /v1/account/credentials", h.handleCreateExchangeCredential),
		auth("PUT /v1/account/credentials/{id}", h.handleUpdateExchangeCredential),
		auth("DELETE /v1/account/credentials/{id}", h.handleDeleteExchangeCredential),
		auth("POST /v1/account/credentials/{id}/check", h.handleCheckExchangeCredential),

		// The accounts behind the keys, their read-only keys, what they hold, and
		// what moved and was traded (issues #374, #344). None of these moves money.
		auth("GET /v1/account/venue-accounts", h.handleListVenueAccounts),
		auth("PUT /v1/account/venue-accounts/{id}", h.handleDescribeVenueAccount),
		auth("POST /v1/account/venue-keys", h.handleCreateVenueKey),
		auth("DELETE /v1/account/venue-keys/{id}", h.handleDeleteVenueKey),
		auth("GET /v1/wallets", h.handleWallets),
		auth("GET /v1/wallets/activity", h.handleWalletActivity),
		auth("PUT /v1/wallets/activity/{id}/purpose", h.handleSetMovementPurpose),
		auth("GET /v1/wallets/networks", h.handleWalletNetworks),
		auth("GET /v1/wallets/addresses", h.handleWalletAddresses),

		// Planning and following the moves an operator makes by hand (issue #382).
		// None of these moves money either.
		auth("GET /v1/transfers/plan", h.handlePlanTransfer),
		auth("GET /v1/transfers", h.handleListTransfers),
		auth("POST /v1/transfers", h.handleCreateTransfer),
		auth("GET /v1/transfers/{id}", h.handleGetTransfer),
		auth("POST /v1/transfers/{id}/match", h.handleMatchTransfer),
		auth("POST /v1/transfers/{id}/confirm", h.handleConfirmTransfer),
		auth("POST /v1/transfers/{id}/cancel", h.handleCancelTransfer),
		// Moves that Gembo sends inside a venue (issue #384). The api records
		// what a user confirmed; wallet-manager alone sends it.
		auth("GET /v1/moves/plan", h.handlePlanMove),
		auth("POST /v1/moves", h.handleCreateMove),
		auth("POST /v1/moves/{id}/continue", h.handleContinueMove),
		auth("POST /v1/moves/{id}/stop", h.handleStopMove),
		auth("POST /v1/moves/{id}/resolve", h.handleResolveMove),
		auth("POST /v1/moves/pause", h.handlePauseMoves),
		auth("DELETE /v1/moves/pause", h.handleResumeMoves),
		auth("GET /v1/move-limits", h.handleGetMoveLimits),
		auth("PUT /v1/move-limits/{coin}", h.handleSetMoveLimits),
		auth("DELETE /v1/move-limits/{coin}", h.handleDeleteMoveLimits),
		auth("POST /v1/account/transfer-keys", h.handleCreateTransferKey),
		auth("DELETE /v1/account/transfer-keys/{id}", h.handleDeleteTransferKey),

		auth("GET /v1/rebalance", h.handleRebalance),
		auth("PUT /v1/rebalance/settings/{coin}", h.handleSetRebalance),
		auth("DELETE /v1/rebalance/settings/{coin}", h.handleDeleteRebalance),

		auth("GET /v1/account/workspaces", h.handleGetWorkspaces),
		auth("PUT /v1/account/workspaces", h.handleSaveWorkspaces),

		// Positions
		auth("POST /v1/positions/preflight-open", h.handlePreflightOpenPosition),
		trading("POST /v1/positions", h.handleCreatePosition),
		auth("GET /v1/positions", h.handleListPositions),
		auth("GET /v1/positions/{id}", h.handleGetPosition),
		trading("POST /v1/positions/{id}/close", h.handleClosePosition),
		trading("POST /v1/positions/{id}/size", h.handleAdjustPositionSize),
		trading("POST /v1/positions/{id}/margin", h.handleTransferMargin),
		auth("GET /v1/positions/{id}/margin-transfers", h.handleListMarginTransfers),
		auth("GET /v1/positions/{id}/margin/preview", h.handlePreviewMargin),
		auth("GET /v1/positions/{id}/margin/auto", h.handleGetMarginTopUp),
		trading("PUT /v1/positions/{id}/margin/auto", h.handleSetMarginTopUp),
		auth("DELETE /v1/positions/{id}/margin/auto", h.handleDeleteMarginTopUp),
		auth("GET /v1/positions/{id}/margin/close", h.handleGetMarginClose),
		trading("PUT /v1/positions/{id}/margin/close", h.handleSetMarginClose),
		auth("DELETE /v1/positions/{id}/margin/close", h.handleDeleteMarginClose),
		auth("DELETE /v1/positions/{id}", h.handleDeletePosition),
		auth("GET /v1/positions/{id}/orders", h.handleListPositionOrders),
		auth("GET /v1/positions/{id}/funding", h.handleListPositionFunding),

		// Deals, their timeline and the report over them (issues #210 to #212),
		// and entering and cancelling them (issue #214).
		trading("POST /v1/deals", h.handleEnterDeal),
		auth("GET /v1/deals", h.handleListDeals),
		auth("GET /v1/deals/report", h.handleDealReport),
		auth("GET /v1/deals/{id}", h.handleGetDeal),
		auth("POST /v1/deals/{id}/cancel", h.handleCancelDeal),

		// Entry and exit by rules (issue #362): the running orders, what their
		// conditions read now, and exit rules for an open position.
		auth("GET /v1/work-orders", h.handleListWorkOrders),
		trading("POST /v1/work-orders", h.handleCreateWorkOrder),
		auth("GET /v1/work-orders/{id}", h.handleGetWorkOrder),
		trading("PUT /v1/work-orders/{id}", h.handleChangeWorkOrder),
		auth("DELETE /v1/work-orders/{id}", h.handleCancelWorkOrder),

		// P&L from the venue fills (issue #69).
		auth("GET /v1/positions/{id}/pnl", h.handleGetPositionPnL),
		auth("GET /v1/pnl/summary", h.handlePnLSummary),
		auth("POST /v1/pnl/recompute", h.handleRecomputePnL),

		// P&L against the venues' own ledgers (issue #70).
		auth("GET /v1/positions/{id}/reconciliation", h.handleGetPositionReconciliation),
		auth("GET /v1/pnl/reconciliation", h.handlePnLReconciliation),

		// Order guard: its state (issue #66). Halting and resuming the platform are
		// the admin API's (issue #398): these two refuse, and say what to do.
		auth("GET /v1/order-guard", h.handleGetOrderGuard),
		auth("POST /v1/order-guard/halt", h.handleHaltOrderGuard),
		auth("POST /v1/order-guard/resume", h.handleResumeOrderGuard),

		// A user's pause of their own trading (issue #398). Pausing always
		// works; resuming can let what waits open, so the switch holds it.
		auth("GET /v1/trading/pause", h.handleGetTradingPause),
		auth("POST /v1/trading/pause", h.handlePauseTrading),
		tradingSaying("DELETE /v1/trading/pause", msgBrowserResumeTradingOff, h.handleResumeTrading),

		// Notifications: each user's inbox, which notifier fills (issue #356).
		auth("GET /v1/notifications", h.handleListNotifications),
		auth("GET /v1/notifications/{id}", h.handleGetNotification),
		auth("POST /v1/notifications/read", h.handleReadNotifications),

		// Where they are pushed: the user's webhooks, which notifier calls (issue
		// #358).
		auth("GET /v1/notification-destinations", h.handleListDestinations),
		auth("POST /v1/notification-destinations", h.handleCreateDestination),
		auth("PUT /v1/notification-destinations/{id}", h.handleUpdateDestination),
		auth("DELETE /v1/notification-destinations/{id}", h.handleDeleteDestination),
		auth("POST /v1/notification-destinations/{id}/test", h.handleTestDestination),

		// The distances to liquidation at which position-manager's risk watcher
		// tells a user (issue #360).
		auth("GET /v1/liquidation-warnings", h.handleGetLiquidationWarnings),
		auth("PUT /v1/liquidation-warnings", h.handleSetLiquidationWarnings),

		// How near its limit an entry or exit rule must be for position-manager
		// to tell a user that it is close (issue #371).
		auth("GET /v1/rule-warnings", h.handleGetRuleWarnings),
		auth("PUT /v1/rule-warnings", h.handleSetRuleWarnings),

		// WebSocket: authenticated by requireAuth before the upgrade, with a bearer
		// token or the browser's session cookie and its origin (issue #275); the
		// socket is closed when the session ends (watchSocket).
		auth("/v1/arbitrage/ws", h.onMarket((*marketapi.Handlers).ArbitrageFeed)),

		// Admin
		auth("DELETE /v1/flush", h.handleFlushAll),
	}
}

// newMux serves the routes. It returns an http.Handler, not the ServeMux, so
// that no route can be added to a Handler without being in the table.
func newMux(routes []route) http.Handler {
	mux := http.NewServeMux()
	for _, r := range routes {
		mux.HandleFunc(r.pattern, r.handler)
	}
	return mux
}
