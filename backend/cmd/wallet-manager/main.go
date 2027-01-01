// Command wallet-manager sends the moves of money that users confirmed between
// the wallets and accounts of one venue (issue #384, phase 3 of #344). It is the
// one process that moves money and the one that can open a transfer key. It uses
// the database and the venues, not Redis, and serves nothing.
//
//	wallet-manager               run
//	wallet-manager -generate-key print a new key pair for transfer keys
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/pkg/startup"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/pkg/transferkey/unseal"
	walletmanager "github.com/zeroclap/gembo/internal/service/wallet-manager"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// venues builds what talks to a venue with a transfer key.
type venues struct{ log *slog.Logger }

func (v venues) Mover(key domain.CredentialKey, guard *transferguard.Guard) (base.InternalMover, error) {
	return exchanges.NewInternalMover(v.log, key, guard)
}

func (v venues) Reader(key domain.CredentialKey) (base.AccountReader, error) {
	return exchanges.NewAccountReader(v.log, key)
}

// noKey opens nothing, for a process that was given no private key and so sends
// nothing.
type noKey struct{}

func (noKey) Open(transferkey.Binding, []byte) (transferkey.Secrets, error) {
	return transferkey.Secrets{}, errors.New("TRANSFER_KEYS_PRIVATE_KEY_BASE64 is not set")
}

func main() {
	generate := flag.Bool("generate-key", false, "print a new key pair for transfer keys and stop")
	flag.Parse()
	if *generate {
		public, private, err := transferkey.GenerateKeyPair()
		if err != nil {
			fmt.Fprintln(os.Stderr, "generate key:", err)
			os.Exit(1)
		}
		fmt.Printf("TRANSFER_KEYS_PUBLIC_KEY_BASE64=%s\nTRANSFER_KEYS_PRIVATE_KEY_BASE64=%s\n", public, private)
		return
	}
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

	if err := startup.Check(cfg, startup.Needs{Database: true, OpensTransferKeys: true}); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if cfg.Database.URL == "" {
		log.Error("DATABASE_URL is required for wallet-manager")
		os.Exit(1)
	}
	settings, err := transferguard.SettingsFrom(cfg)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	var opener walletmanager.Opener = noKey{}
	if key := cfg.Security.TransferKeysPrivateKeyBase64; key != "" {
		o, err := unseal.New(key)
		if err != nil {
			log.Error("transfer key", "error", err)
			os.Exit(1)
		}
		opener = o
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

	log.Info("wallet-manager starting", "env", cfg.Env, "transfer_guard", settings.Mode, "internal_moves", settings.InternalMoves)
	manager := walletmanager.New(ps, opener, venues{log}, transferguard.New(settings), log)
	if err := manager.Run(ctx); err != nil && ctx.Err() == nil {
		log.Error("wallet-manager exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("wallet-manager stopped")
}
