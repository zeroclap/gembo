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
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
)

// Trader is the position execution engine. It runs three concurrent loops:
//   - Executor: subscribes to Redis Pub/Sub for pending/closing position signals
//   - Position Reactor: subscribes to exchange position state events from the collector
//   - FundingTracker: periodically checks for new funding payments
//   - SpreadMonitor: closes open spread positions on their target, stop-loss or
//     max hold: on a poll, and on the quotes of their legs (spread_monitor.go)
//   - Armed entry: opens armed deals once their conditions are met: on a poll,
//     and when the offer of a deal is written or removed (armed.go)
//   - Fill sync: records venue trades and the P&L of each position (fills.go)
//   - Risk watcher: tells a user when a leg of theirs is close to liquidation,
//     and sends nothing (risk_watcher.go)
//   - Margin top-up: adds margin to a leg of a position that opted in, within
//     the guard's caps (topup.go)
//   - Closing in time: closes a position that opted in before a venue takes one
//     of its legs (margin_close.go)
type Trader struct {
	registry      *base.PrivateExchangeRegistry
	store         store.PositionStore
	userStore     store.UserStore
	marketStore   store.Store // Redis store for ticker data (used by SpreadMonitor).
	redis         *goredis.Client
	logger        *slog.Logger
	cfg           config.PositionManagerConfig
	spreadMonitor *SpreadMonitor
	// eventEvery is the least time between two evaluations of a position by
	// the spread monitor on its legs' quotes (issue #251), or of an armed deal
	// on its offer (issue #252).
	eventEvery time.Duration
	// armed is the deals that wait to be entered (issue #216). Nil enters none.
	armed *armedEntries
	// work is the deals that are entered and exited by rules, in chunks (issue
	// #362). Nil runs none; a first chunk also needs armed.
	work *workOrders
	// quality says which quotes and books may be acted on: the spread monitor's
	// (issue #60), a stepped open's price range and an open's max impact.
	quality domain.QualityPolicy
	// depthReaders reads each venue's public order book, for an open with a max
	// impact (issue #177). Without one, such an order is not sent.
	depthReaders map[string]base.DepthReader
	// guard decides every order and margin call (issue #66). Nil sends nothing.
	guard *orderguard.Guard
	// feeds holds the automatic orders that act on a position feed that is not
	// current (issue #68). Nil holds them all.
	feeds *feedGate
	// pnl keeps fills and P&L (issue #69). Nil records neither.
	pnl store.PnLStore
	// ledger keeps the venues' ledger rows and equity snapshots (issue #70). Nil
	// reads neither.
	ledger store.LedgerStore
	// risk keeps what the risk watcher told (issue #360). Nil watches nothing.
	risk store.RiskWatchStore
	// ruleWatch keeps what the rule watcher told of the work orders (issue
	// #371). Nil watches none.
	ruleWatch store.WorkWatchStore
	// executions is the execution log (issue #362). Nil records nothing.
	executions *execlog.Log

	// reactMu is held while the reactor handles an event, and held lists the
	// positions it leaves alone; see holdPosition.
	reactMu sync.Mutex
	held    sync.Map
	// lost are the losses of a leg already written to a deal's timeline
	// (reactor.go, issue #356). reactMu guards it.
	lost map[suspectKey]bool

	// suspects are the legs that lost contracts no order of Gembo's took, to be
	// looked at in the venue's trades (liquidation.go, issue #221).
	suspectMu sync.Mutex
	suspects  map[suspectKey]*suspect

	// holds are the automatic orders that the feed gate last answered no to, so
	// that each change is recorded once on the deal (trace.go).
	holdsMu sync.Mutex
	holds   map[feedHoldKey][]staleLeg

	clientMu  sync.RWMutex
	clients   map[string]cachedClient // send orders, through the guard
	readers   map[string]cachedClient // only read, for the fill sync
	newClient newClientFunc

	// topUps is the positions that opted into automatic margin top-up (issue
	// #377). Nil tops up none.
	topUps store.MarginTopUpStore

	// closes is the positions that opted into being closed before a venue takes
	// a leg (issue #379). Nil closes none. urgent are the closes the executor has
	// to carry out before anything it has not started, closeReaders the clients
	// the venues are read with to decide them, which can send nothing, and
	// rootCtx the executor's own context, set and read by its goroutine only.
	closes       store.MarginCloseStore
	urgent       chan urgentClose
	closeReaders map[string]cachedClient
	rootCtx      context.Context

	// Margin transfers (issue #352): their store, the clients they go through,
	// the waits before each look for one at its venue, and a lock per account.
	margins       store.MarginTransferStore
	marginClients map[string]cachedClient
	marginChecks  []time.Duration
	accountLocks  sync.Map
}

// Option is a functional option for configuring a Trader.
type Option func(*Trader)

// WithMarketStore sets the market data store (Redis) for the spread monitor and
// the armed evaluator.
func WithMarketStore(st store.Store) Option {
	return func(t *Trader) { t.marketStore = st }
}

// WithEventInterval sets the least time between two evaluations of a spread
// position on a quote of its legs (issue #251), and of an armed deal on a write
// of its offer (issue #252), so that a contract whose quote or offer changes many
// times a second cannot make position-manager read the store as often. The
// default is config.DefaultMinSymbolInterval, which is
// arbitrage_worker.min_symbol_interval.
func WithEventInterval(d time.Duration) Option {
	return func(t *Trader) { t.eventEvery = d }
}

// WithQualityPolicy sets the thresholds a quote or a book must meet for an order
// to be decided on it. The default is domain.DefaultQualityPolicy.
func WithQualityPolicy(p domain.QualityPolicy) Option {
	return func(t *Trader) { t.quality = p }
}

// WithGuard sets the order guard. Without one nothing is sent.
func WithGuard(g *orderguard.Guard) Option {
	return func(t *Trader) { t.guard = g }
}

// WithExecutionLog sets where the decisions of entry and exit orders are
// recorded (issue #362).
func WithExecutionLog(l *execlog.Log) Option {
	return func(t *Trader) { t.executions = l }
}

// WithPnLStore sets where fills and P&L are kept. Without one neither is
// recorded.
func WithPnLStore(ps store.PnLStore) Option {
	return func(t *Trader) { t.pnl = ps }
}

// WithLedgerStore sets where the venues' ledgers and equity snapshots are kept.
// Without one neither is read.
func WithLedgerStore(ls store.LedgerStore) Option {
	return func(t *Trader) { t.ledger = ls }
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
		clients:  make(map[string]cachedClient),
		readers:  make(map[string]cachedClient),

		urgent:       make(chan urgentClose, urgentCloses),
		closeReaders: make(map[string]cachedClient),

		marginClients: make(map[string]cachedClient),
		marginChecks:  marginChecks,
		newClient:     exchanges.NewPrivateExchangeFromCredential,
	}
	for _, o := range opts {
		o(t)
	}
	if t.feeds == nil {
		t.feeds = newFeedGate(redisFeed{rc}, maxFeedAge, t.logger)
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
	// Before anything else opens: an armed open that was claimed and not sent
	// is not sent now.
	if t.armed != nil {
		t.failUnsentArmedOpens(ctx)
	}

	// Reconcile positions before entering the main loops. This catches
	// closures, partial closes, and stuck transitions that happened while
	// the trader was offline (Redis pubsub events are fire-and-forget).
	if err := t.reconcileOnStartup(ctx); err != nil {
		t.logger.Error("position reconciliation failed, continuing", "error", err)
	}

	g, ctx := errgroup.WithContext(ctx)

	// Margin requests have a lane of their own, so that none waits behind an
	// open or a close that the executor is carrying out.
	if t.margins != nil {
		g.Go(func() error {
			return t.runMarginLane(ctx)
		})
	}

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

	// Spread monitor: checks open spread positions for auto-close triggers
	// (target, stop-loss, timeout). Its first check, one interval from now, also
	// covers what expired while this process was down; a close signalled before
	// the executor subscribes would be lost.
	if t.spreadMonitor != nil {
		g.Go(func() error {
			return t.spreadMonitor.run(ctx)
		})
	}

	if t.armed != nil {
		g.Go(func() error {
			return t.runArmedEvaluator(ctx)
		})
	}

	if t.work != nil {
		g.Go(func() error {
			return t.runWorkEvaluator(ctx)
		})
	}

	if t.work != nil && t.ruleWatch != nil && t.marketStore != nil {
		g.Go(func() error {
			return newRuleWatcher(t).run(ctx)
		})
	}

	if t.pnl != nil {
		g.Go(func() error {
			return t.runFillSync(ctx)
		})
	}

	if t.ledger != nil {
		g.Go(func() error {
			return t.runLedgerSync(ctx)
		})
	}

	if t.closes != nil {
		g.Go(func() error {
			return newCloser(t).run(ctx)
		})
	}

	if t.topUps != nil && t.margins != nil {
		g.Go(func() error {
			return newTopper(t).run(ctx)
		})
	}

	if t.risk != nil && t.marketStore != nil {
		g.Go(func() error {
			return newRiskWatcher(t).run(ctx)
		})
	}

	t.logger.Info("trader started",
		"funding_check_interval", t.cfg.FundingCheckInterval,
		"leverage", t.cfg.Leverage,
		"margin_mode", t.cfg.MarginMode,
	)

	return g.Wait()
}

// eventInterval is the least time between two evaluations of a position on a
// quote, or of a deal on its offer.
func (t *Trader) eventInterval() time.Duration {
	if t.eventEvery > 0 {
		return t.eventEvery
	}
	return config.DefaultMinSymbolInterval
}

// noteSpreadPosition tells the spread monitor, if there is one, that a position
// was just written with the status it has now (open, closed), so that it watches
// the legs of an open spread position and drops those of one that is not. The
// monitor's poll sets right whatever this misses.
func (t *Trader) noteSpreadPosition(p *domain.Position) {
	t.spreadMonitor.note(p)
}

// fundingCheckInterval returns the configured funding check interval with a sensible default.
func (t *Trader) fundingCheckInterval() time.Duration {
	if t.cfg.FundingCheckInterval > 0 {
		return t.cfg.FundingCheckInterval
	}
	return 5 * time.Minute
}
