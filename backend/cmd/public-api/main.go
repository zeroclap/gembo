// Command public-api serves Gembo's market data to anyone, with no account
// (issue #393). It reads the Redis that its own market-data-collector and
// arbitrage-worker fill, holds no secret, and has no path to accounts, keys,
// orders or Postgres: see internal/service/publicapi.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/service/publicapi"
	"github.com/zeroclap/gembo/internal/store/redismarket"
)

func main() {
	_ = godotenv.Load()

	cfgPath := os.Getenv("CONFIG_PATH")
	if cfgPath == "" {
		cfgPath = "configs/config.yaml"
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		_, _ = os.Stderr.WriteString("load config: " + err.Error() + "\n")
		os.Exit(1)
	}

	log := logger.New(cfg.Log)

	if err := publicapi.CheckStartup(cfg); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	webOrigins, err := cfg.WebOriginList()
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	limits, err := publicapi.LimitsOf(cfg.PublicAPI)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	// The venues of this host are those its collector runs.
	var venues []string
	for _, e := range cfg.Exchanges {
		if e.Enabled {
			venues = append(venues, e.ID)
		}
	}
	if len(venues) == 0 {
		log.Error("refusing to start", "error", "no exchanges enabled")
		os.Exit(1)
	}

	rc := goredis.NewClient(&goredis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	defer func() { _ = rc.Close() }()

	handler, err := publicapi.New(redismarket.New(rc),
		publicapi.WithVenues(venues...),
		publicapi.WithEnvironment(cfg.Env),
		publicapi.WithWebOrigins(webOrigins...),
		publicapi.WithQualityPolicy(cfg.QuoteQuality.ToDomain()),
		publicapi.WithUpdates(rc),
		publicapi.WithLimits(limits),
	)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              cfg.Server.Addr(),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		log.Info("public api server starting", "addr", srv.Addr, "exchanges", venues)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	})

	g.Go(func() error {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		log.Info("shutting down public api server")
		return srv.Shutdown(shutCtx)
	})

	if err := g.Wait(); err != nil && err != context.Canceled {
		log.Error("public api server exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("public api server stopped")
}
