// Command migrate applies the database migrations of this build and exits. A
// release runs it once, before its services start, and starts none of them
// when it fails (deployments/release, issue #76).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/joho/godotenv"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/pkg/startup"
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
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}

	log := logger.New(cfg.Log)
	slog.SetDefault(log) // the store says through it why it did not migrate

	if err := startup.Check(cfg, startup.Needs{Database: true}); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if cfg.Database.URL == "" {
		log.Error("DATABASE_URL is required for migrate")
		os.Exit(1)
	}

	ps, err := pgstore.New(context.Background(), cfg.Database.URL)
	if err != nil {
		log.Error("postgres connect", "error", err)
		os.Exit(1)
	}
	defer ps.Close()

	if err := ps.RunMigrations(); err != nil {
		log.Error("postgres migrations", "error", err)
		ps.Close()
		os.Exit(1)
	}
	log.Info("database migrated")
}
