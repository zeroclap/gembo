// Command position-manager is the position execution engine for Gembo. It
// subscribes to Redis Pub/Sub signals from the API, executes market orders on
// exchanges, monitors open positions, and tracks funding payments. It is the
// only process that sends orders, each through internal/pkg/orderguard.
package main

import (
	"context"
	"encoding/json"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"
	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/pkg/startup"
	positionmanager "github.com/zeroclap/gembo/internal/service/position-manager"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

func main() {
	_ = godotenv.Load()

	cfgPath := os.Getenv("CONFIG_PATH")
	if cfgPath == "" {
		cfgPath = "configs/config.yaml"
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		os.Stderr.WriteString("load config: " + err.Error() + "\n")
		os.Exit(1)
	}

	log := logger.New(cfg.Log)

	if err := startup.Check(cfg, startup.Needs{Database: true, CredentialKey: true}); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	guardSettings, err := orderguard.SettingsFrom(cfg)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	rc := goredis.NewClient(&goredis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	defer rc.Close()

	if cfg.Database.URL == "" {
		log.Error("DATABASE_URL is required for the position-manager")
		os.Exit(1)
	}
	ctx := context.Background()
	ps, err := pgstore.New(ctx, cfg.Database.URL)
	if err != nil {
		log.Error("postgres connect", "error", err)
		os.Exit(1)
	}
	if cfg.Security.CredentialsEncryptionKeyBase64 != "" {
		cipher, err := security.NewCredentialCipherFromBase64(cfg.Security.CredentialsEncryptionKeyBase64)
		if err != nil {
			log.Error("credentials encryption init", "error", err)
			os.Exit(1)
		}
		ps.WithCredentialCipher(cipher)
		log.Info("credentials encryption enabled")
	}
	defer ps.Close()

	if err := ps.RunMigrations(); err != nil {
		log.Error("postgres migrations", "error", err)
		os.Exit(1)
	}
	if err := startup.CheckStoredCredentials(ctx, cfg, ps); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	log.Info("postgres connected and migrated")

	// Registry is intentionally empty in DB-only credential mode.
	reg := base.NewPrivateExchangeRegistry()

	// Public order books, which an open with a max impact reads before each of
	// its orders (issue #177). No credential and no order goes through these.
	depthReaders := map[string]base.DepthReader{}
	for _, ex := range exchanges.BuildPublicRegistry(cfg, log).All() {
		if reader, ok := ex.(base.DepthReader); ok {
			depthReaders[ex.ID()] = reader
		}
		// The first read of a venue must not wait for its market list.
		if warmer, ok := ex.(base.DepthWarmer); ok {
			go func() {
				if err := warmer.WarmDepth(); err != nil {
					log.Warn("warm order books", "exchange", ex.ID(), "error", err)
				}
			}()
		}
	}

	marketStore := redistore.New(rc)

	// Published so that the api shows what is enforced here, not what the api's
	// own configuration says.
	published, err := json.Marshal(guardSettings)
	if err == nil {
		err = ps.SaveOrderGuardSettings(ctx, published)
	}
	if err != nil {
		log.Error("publish order guard settings", "error", err)
		os.Exit(1)
	}
	quality := cfg.QuoteQuality.ToDomain()
	guard := orderguard.New(guardSettings, ps, ps, marketStore,
		orderguard.WithMaxPriceAge(quality.MaxTickerAge),
		orderguard.WithTopUpSpend(ps),
		orderguard.WithLogger(log),
	)
	log.Info("order guard", "mode", guardSettings.Mode,
		"auto_close", guardSettings.Automatic.AutoClose,
		"rebalance", guardSettings.Automatic.Rebalance,
		"spread_monitor", guardSettings.Automatic.SpreadMonitor,
		"reconcile", guardSettings.Automatic.Reconcile,
		"armed_entry", guardSettings.Automatic.ArmedEntry,
		"exit_order", guardSettings.Automatic.ExitOrder,
		"margin_topup", guardSettings.Automatic.MarginTopUp,
		"margin_close", guardSettings.Automatic.MarginClose,
	)
	if missing := orderguard.MissingCaps(guardSettings.Caps); len(missing) > 0 {
		log.Warn("order guard: nothing that opens or increases exposure is allowed, caps are not set",
			"env", cfg.Env, "missing", missing)
	}
	if missing := guardSettings.MissingTopUpCaps(); guardSettings.Automatic.MarginTopUp && len(missing) > 0 {
		log.Warn("order guard: no margin is added automatically, caps of top-ups are not set",
			"env", cfg.Env, "missing", missing)
	}

	executions, err := execlog.New(log, execlog.WithDir(cfg.PositionManager.ExecutionLogDir, cfg.PositionManager.ExecutionLogKeep))
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	defer func() { _ = executions.Close() }()
	if cfg.PositionManager.ExecutionLogDir == "" {
		log.Warn("execution log: no directory set, its records are kept only as long as this process's log")
	}

	t := positionmanager.New(reg, ps, rc, log, cfg.PositionManager,
		positionmanager.WithExecutionLog(executions),
		positionmanager.WithMarketStore(marketStore),
		positionmanager.WithUserStore(ps),
		positionmanager.WithMarginTransferStore(ps),
		positionmanager.WithMarginTopUps(ps),
		positionmanager.WithMarginCloses(ps),
		positionmanager.WithGuard(guard),
		positionmanager.WithQualityPolicy(quality),
		positionmanager.WithDepthReaders(depthReaders),
		positionmanager.WithPnLStore(ps),
		positionmanager.WithLedgerStore(ps),
		positionmanager.WithArmedDeals(ps),
		positionmanager.WithWorkOrders(ps),
		positionmanager.WithRiskWatch(ps),
		positionmanager.WithRuleWatch(ps),
		positionmanager.WithEventInterval(cfg.ArbitrageWorker.MinInterval()),
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Info("position-manager starting", "credential_mode", "db_only")
	if err := t.Run(ctx); err != nil && err != context.Canceled {
		log.Error("position-manager exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("position-manager stopped")
}
