// Command notifier fills each user's inbox from the deal timeline and numbers
// what joins it (issue #356, design in #350). It uses the database alone: no
// Redis, no venue and no exchange key.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/service/notifier"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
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
	slog.SetDefault(log)

	if err := cfg.CheckStartup(config.Needs{Database: true}); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if cfg.Database.URL == "" {
		log.Error("DATABASE_URL is required for the notifier")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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
	if err := cfg.CheckStoredCredentials(ctx, ps); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	log.Info("notifier starting")
	if err := notifier.New(ps, log).Run(ctx); err != nil && ctx.Err() == nil {
		log.Error("notifier exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("notifier stopped")
}
