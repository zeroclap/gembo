// Package trader implements the position execution engine. It subscribes to
// Redis Pub/Sub for position open/close requests, executes market orders on
// both exchanges concurrently, monitors open positions, and tracks funding
// payments.
package positionmanager

import (
	"context"
	"log/slog"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
)

// Trader is the position execution engine. It runs three concurrent loops:
//   - Executor: subscribes to Redis Pub/Sub for pending/closing position signals
//   - Position Reactor: subscribes to exchange position state events from the collector
//   - FundingTracker: periodically checks for new funding payments
//   - SpreadMonitor: subscribes to ticker events, monitors spread position auto-close triggers
type Trader struct {
	registry      *base.PrivateExchangeRegistry
	store         store.PositionStore
	userStore     store.UserStore
	marketStore   store.Store // Redis store for ticker data (used by SpreadMonitor).
	redis         *goredis.Client
	logger        *slog.Logger
	cfg           config.PositionManagerConfig
	spreadMonitor *SpreadMonitor
	// quality says which quotes the spread monitor may act on (issue #60).
	quality domain.QualityPolicy
	// guard decides every order and margin call (issue #66). Nil sends nothing.
	guard *orderguard.Guard

	// reactMu is held while the reactor handles an event, and held lists the
	// positions it leaves alone; see holdPosition.
	reactMu sync.Mutex
	held    sync.Map

	clientMu sync.RWMutex
	clients  map[string]base.PrivateExchange
}

// Option is a functional option for configuring a Trader.
type Option func(*Trader)

// WithMarketStore sets the market data store (Redis) for the spread monitor.
func WithMarketStore(st store.Store) Option {
	return func(t *Trader) { t.marketStore = st }
}

// WithQualityPolicy sets the thresholds a quote must meet for the spread monitor
// to act on it. The default is domain.DefaultQualityPolicy.
func WithQualityPolicy(p domain.QualityPolicy) Option {
	return func(t *Trader) { t.quality = p }
}

// WithGuard sets the order guard. Without one nothing is sent.
func WithGuard(g *orderguard.Guard) Option {
	return func(t *Trader) { t.guard = g }
}

// WithUserStore sets the user store used for runtime credential resolution.
func WithUserStore(us store.UserStore) Option {
	return func(t *Trader) { t.userStore = us }
}

// New creates a new Trader.
func New(
	registry *base.PrivateExchangeRegistry,
	st store.PositionStore,
	rc *goredis.Client,
	logger *slog.Logger,
	cfg config.PositionManagerConfig,
	opts ...Option,
) *Trader {
	t := &Trader{
		registry: registry,
		store:    st,
		redis:    rc,
		logger:   logger.With("component", "trader"),
		cfg:      cfg,
		quality:  domain.DefaultQualityPolicy(),
		clients:  make(map[string]base.PrivateExchange),
	}
	for _, o := range opts {
		o(t)
	}
	// Initialize spread monitor if market store is available.
	if t.marketStore != nil {
		t.spreadMonitor = newSpreadMonitor(t, t.marketStore)
	}
	return t
}

// Run starts all trader loops and blocks until ctx is cancelled.
// On startup, it reconciles all active positions against exchange state to
// detect any changes that occurred while the trader was down. Reconciliation
// failures are logged but do not prevent the trader from starting.
func (t *Trader) Run(ctx context.Context) error {
	// Reconcile positions before entering the main loops. This catches
	// closures, partial closes, and stuck transitions that happened while
	// the trader was offline (Redis pubsub events are fire-and-forget).
	if err := t.reconcileOnStartup(ctx); err != nil {
		t.logger.Error("position reconciliation failed, continuing", "error", err)
	}

	// Reconcile spread positions (check for timeouts and trigger closures).
	if t.spreadMonitor != nil {
		if err := t.spreadMonitor.reconcileSpreadPositions(ctx); err != nil {
			t.logger.Error("spread position reconciliation failed, continuing", "error", err)
		}
	}

	g, ctx := errgroup.WithContext(ctx)

	// Executor loop: listens for position open/close signals via Redis Pub/Sub.
	g.Go(func() error {
		return t.runExecutor(ctx)
	})

	// Position Reactor: subscribes to exchange position state events from the
	// collector via Redis pubsub, updates PG, detects closures, auto-closes.
	g.Go(func() error {
		return t.runPositionReactor(ctx)
	})

	// Funding reactor: subscribes to collector funding payment events.
	g.Go(func() error {
		return t.runFundingEventReactor(ctx)
	})

	// Spread monitor: subscribes to ticker events, checks open spread
	// positions for auto-close triggers (target, stop-loss, timeout).
	if t.spreadMonitor != nil {
		g.Go(func() error {
			return t.spreadMonitor.run(ctx)
		})
	}

	t.logger.Info("trader started",
		"funding_check_interval", t.cfg.FundingCheckInterval,
		"leverage", t.cfg.Leverage,
		"margin_mode", t.cfg.MarginMode,
	)

	return g.Wait()
}

// fundingCheckInterval returns the configured funding check interval with a sensible default.
func (t *Trader) fundingCheckInterval() time.Duration {
	if t.cfg.FundingCheckInterval > 0 {
		return t.cfg.FundingCheckInterval
	}
	return 5 * time.Minute
}
