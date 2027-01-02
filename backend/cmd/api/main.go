// Command api starts the HTTP REST API server for gembo.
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
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/pkg/logger"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/pkg/startup"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	serviceapi "github.com/zeroclap/gembo/internal/service/api"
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

	needs := startup.Needs{JWTSecret: true, Database: true, CredentialKey: true, NotificationKey: true, SealsTransferKeys: true}
	if err := startup.Check(cfg, needs); err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	// What the webhooks that users add may reach (issue #358).
	webhookPolicy, err := startup.WebhookPolicy(cfg)
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	// The origins of the browser app that may hold a session (issue #275). A bad
	// one is a mistake that would let the wrong page in or lock the right one out.
	webOrigins, err := cfg.WebOriginList()
	if err != nil {
		log.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if len(webOrigins) == 0 {
		log.Info("no web origins: the browser app cannot sign in (set GEMBO_WEB_ORIGINS)")
	}
	if startup.SetEphemeralJWTSecret(cfg) {
		log.Warn("AUTH_JWT_SECRET is not set: using a random secret, so logins end when the api stops")
	}

	rc := goredis.NewClient(&goredis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	defer rc.Close()

	st := redistore.New(rc)

	// Exchange registry — used for validation and routing, and to read the order
	// books of one pair (issue #176).
	reg := exchanges.BuildPublicRegistry(cfg, log)

	var handlerOpts []serviceapi.HandlerOption
	// The api seals keys that may move money to wallet-manager's public key and
	// cannot open them again (issue #384).
	if public := cfg.Security.TransferKeysPublicKeyBase64; public != "" {
		sealer, err := transferkey.NewSealer(public)
		if err != nil {
			log.Error("refusing to start", "error", err)
			os.Exit(1)
		}
		handlerOpts = append(handlerOpts, serviceapi.WithTransferKeySealer(sealer))
	} else {
		log.Info("no transfer keys public key: no key that moves money can be added (set TRANSFER_KEYS_PUBLIC_KEY_BASE64)")
	}
	handlerOpts = append(handlerOpts, serviceapi.WithRedis(rc))
	handlerOpts = append(handlerOpts, serviceapi.WithJWTSecret(cfg.Auth.JWTSecret))
	handlerOpts = append(handlerOpts, serviceapi.WithTokenTTL(cfg.Auth.TokenTTL))
	// Where this API says it is: the browser shows it, and never works it out.
	handlerOpts = append(handlerOpts, serviceapi.WithEnvironment(cfg.Env), serviceapi.WithWebOrigins(webOrigins...))
	// Whether a browser session may send orders (issue #396): off unless said.
	if cfg.Server.BrowserTrading {
		log.Warn("browser trading is on: a browser session may send and arm orders (server.browser_trading)")
	}
	handlerOpts = append(handlerOpts, serviceapi.WithBrowserTrading(cfg.Server.BrowserTrading))
	// Logout ends a token by writing its id here, so the api refuses every token
	// until this is set (issue #112).
	handlerOpts = append(handlerOpts, serviceapi.WithTokenDenylist(st))
	handlerOpts = append(handlerOpts, serviceapi.WithFundingHistoryStatus(st), serviceapi.WithFundingHistory(st))
	if key := cfg.Security.NotificationsEncryptionKeyBase64; key != "" {
		box, err := security.NewCredentialCipherFromBase64(key)
		if err != nil {
			log.Error("notifications encryption init", "error", err)
			os.Exit(1)
		}
		handlerOpts = append(handlerOpts, serviceapi.WithChannels(box, webhookPolicy))
	} else {
		log.Info("no notifications key: webhooks cannot be added (set NOTIFICATIONS_ENCRYPTION_KEY_BASE64)")
	}

	if cfg.Database.URL != "" {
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
		handlerOpts = append(handlerOpts, serviceapi.WithPositionStore(ps), serviceapi.WithOrderGuardStore(ps),
			serviceapi.WithMarginTransferStore(ps),
			serviceapi.WithMarginTopUpStore(ps),
			serviceapi.WithMarginCloseStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithDealStore(ps), serviceapi.WithWorkOrderStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithNotificationStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithLiquidationLevelStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithRuleWarningStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithPnLStore(ps), serviceapi.WithLedgerStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithUserStore(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithTransfers(ps), serviceapi.WithMoves(ps))
		handlerOpts = append(handlerOpts, serviceapi.WithVenueAccounts(ps, st),
			serviceapi.WithKeyInspector(func(ctx context.Context, key domain.CredentialKey) (domain.KeyInfo, error) {
				// The reader can send nothing: no order, transfer or withdrawal.
				r, err := exchanges.NewAccountReader(log, key)
				if err != nil {
					return domain.KeyInfo{}, err
				}
				return r.InspectKey(ctx)
			}))
	}

	handlerOpts = append(handlerOpts, serviceapi.WithQualityPolicy(cfg.QuoteQuality.ToDomain()))
	handlerOpts = append(handlerOpts, serviceapi.WithDepthWarnImpact(cfg.Depth.WarnImpactPct))
	handler := serviceapi.NewHandler(reg, st, handlerOpts...)
	// The first book read of a venue must not wait for its market list.
	handler.WarmDepth()

	srv := &http.Server{
		Addr:         cfg.Server.Addr(),
		Handler:      handler,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		log.Info("api server starting", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	})

	g.Go(func() error {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		log.Info("shutting down api server")
		return srv.Shutdown(shutCtx)
	})

	if err := g.Wait(); err != nil && err != context.Canceled {
		log.Error("api server exited with error", "error", err)
		os.Exit(1)
	}
	log.Info("api server stopped")
}
