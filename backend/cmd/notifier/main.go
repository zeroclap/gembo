// Command notifier fills each user's inbox from the deal timeline, numbers what
// joins it (issue #356, design in #350) and pushes it to the user's webhooks
// (issue #358). It uses the database alone: no Redis, no venue and no exchange
// key. The key it holds is the one of webhooks.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/pkg/startup"
	"github.com/zeroclap/gembo/internal/pkg/webhook"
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
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}

	log := logger.New(cfg.Log)
	slog.SetDefault(log)

	if err := startup.Check(cfg, startup.Needs{Database: true, NotificationKey: true}); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	policy, err := startup.WebhookPolicy(cfg)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if cfg.Database.URL == "" {
		log.Error("DATABASE_URL is required for the notifier")
		os.Exit(1)
	}
	var options []notifier.Option
	if key := cfg.Security.NotificationsEncryptionKeyBase64; key != "" {
		cipher, err := security.NewCredentialCipherFromBase64(key)
		if err != nil {
			log.Error("notifications encryption init", "error", err)
			os.Exit(1)
		}
		options = append(options, notifier.WithDelivery(cipher, webhook.NewSender(policy)))
	} else {
		log.Warn("NOTIFICATIONS_ENCRYPTION_KEY_BASE64 is not set: nothing is pushed to webhooks")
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
	if err := startup.CheckStoredCredentials(ctx, cfg, ps); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	log.Info("notifier starting")
	if err := notifier.New(ps, log, options...).Run(ctx); err != nil && ctx.Err() == nil {
		log.Error("notifier exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("notifier stopped")
}
