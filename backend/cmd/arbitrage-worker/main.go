// Command arbitrage-worker subscribes to Redis Pub/Sub events (ticker and
// funding rate updates) and recomputes arbitrage opportunities.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"
	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/pkg/latency"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/pkg/startup"
	arbitrageworker "github.com/zeroclap/gembo/internal/service/arbitrage-worker"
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

	if err := startup.Check(cfg, startup.Needs{}); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	rc := goredis.NewClient(&goredis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	defer rc.Close()

	st := redistore.New(rc)

	exchangeIDs := enabledExchangeIDs(cfg)
	if len(exchangeIDs) == 0 {
		log.Error("no exchanges enabled; check config")
		os.Exit(1)
	}

	quality := arbitrage.WithQualityPolicy(cfg.QuoteQuality.ToDomain())
	// The worker reads and writes through timings, which is how it measures
	// itself (internal/service/arbitrage-worker/README.md).
	timings := arbitrageworker.NewTimings(st, latency.IntervalFromEnv())
	// What each funding pair has paid, from the history the collector stores,
	// kept in memory beside the recompute.
	history := arbitrageworker.NewFundingHistory(rc, st, exchangeIDs, log)
	// The calculators only compute, over what the worker holds in memory: they read
	// and write no store here.
	calc := arbitrage.NewCalculator(st, log, quality, arbitrage.WithFundingHistory(history))
	spreadCalc := arbitrage.NewSpreadCalculator(st, log, quality)

	w := arbitrageworker.New(rc, st, calc, spreadCalc, exchangeIDs, log,
		arbitrageworker.WithTimings(timings),
		arbitrageworker.WithMinSymbolInterval(cfg.ArbitrageWorker.MinInterval()),
		arbitrageworker.WithRefreshInterval(cfg.ArbitrageWorker.Refresh()),
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return history.Run(ctx) })
	g.Go(func() error { return w.Run(ctx) })

	log.Info("arbitrage-worker starting", "exchanges", exchangeIDs)
	if err := g.Wait(); err != nil && err != context.Canceled {
		log.Error("arbitrage-worker exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("arbitrage-worker stopped")
}

// enabledExchangeIDs returns IDs of all enabled exchanges from config.
func enabledExchangeIDs(cfg *config.Config) []string {
	var ids []string
	for _, ecfg := range cfg.Exchanges {
		if ecfg.Enabled {
			ids = append(ids, ecfg.ID)
		}
	}
	return ids
}
