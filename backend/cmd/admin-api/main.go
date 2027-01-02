// Command admin-api serves the API of Gembo's staff (issue #398): halting and
// resuming the whole platform, the record of it, the order guard's totals over
// all users, and deleting the market data (issue #401). Its client is
// gembo-admin. It is apart from the private API of users (cmd/api) and the public
// one (cmd/public-api): it has its own port, its own signing key and its own
// sign-in, and it holds no key of a venue. It needs the private API's database
// and its Redis, which holds the ended tokens, the market data and the prices
// the totals are valued at. See internal/service/adminapi.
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
	"github.com/zeroclap/gembo/internal/pkg/startup"
	"github.com/zeroclap/gembo/internal/service/adminapi"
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
		_, _ = os.Stderr.WriteString("load config: " + err.Error() + "\n")
		os.Exit(1)
	}

	log := logger.New(cfg.Log)

	if err := startup.CheckAdminAPI(cfg); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if startup.SetEphemeralAdminJWTSecret(cfg) {
		log.Warn("AUTH_ADMIN_JWT_SECRET is not set: using a random secret, so sign-ins end when the admin api stops")
	}
	if cfg.Database.URL == "" {
		log.Error("refusing to start", "error", "DATABASE_URL is required: the halt and the staff are in PostgreSQL")
		os.Exit(1)
	}

	rc := goredis.NewClient(&goredis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	defer func() { _ = rc.Close() }()

	ctx := context.Background()
	ps, err := pgstore.New(ctx, cfg.Database.URL)
	if err != nil {
		log.Error("postgres connect", "error", err)
		os.Exit(1)
	}
	defer ps.Close()
	if err := ps.RunMigrations(); err != nil {
		log.Error("postgres migrations", "error", err)
		os.Exit(1)
	}

	rs := redistore.New(rc)
	handler, err := adminapi.New(ps, ps, adminapi.Totals{Records: ps, Positions: ps, Prices: rs}, rs, rs,
		adminapi.WithJWTSecret(cfg.Auth.AdminJWTSecret),
		adminapi.WithTokenTTL(cfg.Auth.TokenTTL),
		adminapi.WithEnvironment(cfg.Env),
	)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              cfg.AdminAPI.Addr(),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}

	signalled, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	g, gctx := errgroup.WithContext(signalled)

	g.Go(func() error {
		log.Info("admin api server starting", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	})

	g.Go(func() error {
		<-gctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		log.Info("shutting down admin api server")
		return srv.Shutdown(shutCtx)
	})

	if err := g.Wait(); err != nil && err != context.Canceled {
		log.Error("admin api server exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("admin api server stopped")
}
