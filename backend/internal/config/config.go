// Package config loads configuration from a YAML file with environment variable overrides.
package config

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"

	"github.com/zeroclap/gembo/internal/domain"
)

// Config is the top-level configuration for gembo.
type Config struct {
	// Env is not read from YAML: configs/config.yaml is committed and copied
	// into every image, so it must not be able to relax the startup checks.
	Env             Env                   `yaml:"-"`
	Server          ServerConfig          `yaml:"server"`
	AdminAPI        AdminAPIConfig        `yaml:"admin_api"`
	Redis           RedisConfig           `yaml:"redis"`
	Database        DatabaseConfig        `yaml:"database"`
	Auth            AuthConfig            `yaml:"auth"`
	Security        SecurityConfig        `yaml:"security"`
	Exchanges       []ExchangeCfg         `yaml:"exchanges"`
	MarketFilter    MarketFilterConfig    `yaml:"market_filter"`
	Hooks           HooksConfig           `yaml:"hooks"`
	PositionManager PositionManagerConfig `yaml:"trader"`
	Log             LogConfig             `yaml:"log"`
	QuoteQuality    QuoteQualityConfig    `yaml:"quote_quality"`
	Depth           DepthConfig           `yaml:"depth"`
	ArbitrageWorker ArbitrageWorkerConfig `yaml:"arbitrage_worker"`
	OrderGuard      OrderGuardConfig      `yaml:"order_guard"`
	TransferGuard   TransferGuardConfig   `yaml:"transfer_guard"`
	Notifications   NotificationsConfig   `yaml:"notifications"`
	PublicAPI       PublicAPIConfig       `yaml:"public_api"`
}

// AdminAPIConfig is where admin-api (issue #398), the API of staff, listens. It
// is apart from server, which is the private API's, so that the two run on one
// host from one configuration.
type AdminAPIConfig struct {
	// Host and Port: this machine alone by default. Env overrides:
	// ADMIN_API_HOST, ADMIN_API_PORT.
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
}

// Addr is the address admin-api listens on.
func (c AdminAPIConfig) Addr() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// PublicAPIConfig is what public-api (issue #393), which serves the market data
// to anyone, is limited to. A zero is its default (internal/service/publicapi),
// never no limit.
type PublicAPIConfig struct {
	// RequestsPerMinute is what one client address may ask for, counted in units:
	// a read of a whole list costs more than a read of one thing. Burst is the
	// most units at once. Env overrides: PUBLIC_API_REQUESTS_PER_MINUTE,
	// PUBLIC_API_BURST.
	RequestsPerMinute int `yaml:"requests_per_minute"`
	Burst             int `yaml:"burst"`
	// SocketsPerAddress and MaxSockets are the most live feeds open at once, of
	// one client address and in all. Env overrides:
	// PUBLIC_API_SOCKETS_PER_ADDRESS, PUBLIC_API_MAX_SOCKETS.
	SocketsPerAddress int `yaml:"sockets_per_address"`
	MaxSockets        int `yaml:"max_sockets"`
	// TrustedProxies are the addresses or networks of the reverse proxies whose
	// X-Forwarded-For names the client. With none, which is the default, the
	// client is whoever connected. Env override: PUBLIC_API_TRUSTED_PROXIES
	// (comma-separated).
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// TransferGuardConfig is what the check before every move of money
// (internal/pkg/transferguard, issue #384) is set to. wallet-manager reads it,
// and publishes what it runs with. It is apart from the order guard, whose kill
// switch stops moves too.
type TransferGuardConfig struct {
	// Mode is off (the default, and what empty means), dry_run or live. Env
	// override: TRANSFER_GUARD_MODE.
	Mode string `yaml:"mode"`
	// InternalMoves switches the moves between wallets and accounts of one venue.
	// Env override: TRANSFER_GUARD_INTERNAL_MOVES.
	InternalMoves bool `yaml:"internal_moves"`
	// Ceilings holds one profile per environment, by coin; GEMBO_ENV picks it. A
	// user's own limits are under it, and a coin with no ceiling is not moved.
	Ceilings map[Env]map[string]TransferCaps `yaml:"ceilings"`
}

// TransferCaps are the most of a coin, in that coin, that one move, one UTC day,
// one destination in one day and what is under way may be. A figure that is zero
// or missing is not "no limit": nothing of the coin is moved until all are set.
type TransferCaps struct {
	PerTransfer          decimal.Decimal `yaml:"per_transfer" json:"per_transfer"`
	PerDay               decimal.Decimal `yaml:"per_day" json:"per_day"`
	PerDestinationPerDay decimal.Decimal `yaml:"per_destination_per_day" json:"per_destination_per_day"`
	InTransit            decimal.Decimal `yaml:"in_transit" json:"in_transit"`
}

// NotificationsConfig is what the delivery of notifications is set to (issue
// #358). The api and notifier read it.
type NotificationsConfig struct {
	// AllowedNetworks are networks, such as 10.0.0.0/8, that a webhook may
	// reach although they are not public: a receiver on a private network. Only
	// the server's configuration sets it, never the API. Env override:
	// NOTIFICATIONS_ALLOWED_NETWORKS (comma-separated).
	AllowedNetworks []string `yaml:"allowed_networks"`
}

// OrderGuardConfig is what the check before every order and margin call
// (internal/pkg/orderguard, issue #66) is set to. position-manager reads it.
type OrderGuardConfig struct {
	// Mode is off (the default, and what empty means), dry_run or live.
	Mode string `yaml:"mode"`
	// Automatic switches the paths that send orders with nobody asking.
	Automatic AutomaticPaths `yaml:"automatic"`
	// Caps holds one profile per environment; GEMBO_ENV picks it.
	Caps map[Env]OrderCaps `yaml:"caps"`
}

// AutomaticPaths is the switch of each path that sends orders on its own. All
// are off unless set.
type AutomaticPaths struct {
	AutoClose     bool `yaml:"auto_close" json:"auto_close"`         // close the other leg when one leg is gone
	Rebalance     bool `yaml:"rebalance" json:"rebalance"`           // reduce the other leg after a partial close
	SpreadMonitor bool `yaml:"spread_monitor" json:"spread_monitor"` // target, stop-loss and timeout closes
	Reconcile     bool `yaml:"reconcile" json:"reconcile"`           // orders sent by startup reconciliation
	ArmedEntry    bool `yaml:"armed_entry" json:"armed_entry"`       // open an armed deal once its conditions are met
	ExitOrder     bool `yaml:"exit_order" json:"exit_order"`         // close by the exit rules of a work order
	MarginTopUp   bool `yaml:"margin_topup" json:"margin_topup"`     // add margin to a leg near liquidation
	MarginClose   bool `yaml:"margin_close" json:"margin_close"`     // close a pair before a leg is liquidated
}

// OrderCaps are the limits of one environment, in the quote currency (USDT). A
// cap that is zero or missing is not "no limit": every order that opens or
// increases exposure is refused until it is set.
type OrderCaps struct {
	MaxOrderNotional      decimal.Decimal `yaml:"max_order_notional_usd" json:"max_order_notional_usd"`
	MaxLegNotional        decimal.Decimal `yaml:"max_leg_notional_usd" json:"max_leg_notional_usd"`
	MaxVenueGrossNotional decimal.Decimal `yaml:"max_venue_gross_notional_usd" json:"max_venue_gross_notional_usd"`
	MaxOpenPositions      int             `yaml:"max_open_positions" json:"max_open_positions"`
	MaxLeverage           int             `yaml:"max_leverage" json:"max_leverage"`
	MaxDailyRealizedLoss  decimal.Decimal `yaml:"max_daily_realized_loss_usd" json:"max_daily_realized_loss_usd"`
	// MarginTopUp are the limits of automatic margin top-ups (issue #377). A
	// missing one of these refuses a top-up and nothing else.
	MarginTopUp MarginTopUpCaps `yaml:"margin_topup" json:"margin_topup"`
}

// MarginTopUpCaps are the limits of automatic margin top-ups, in USDT: of one
// transfer, of what a leg and an account are given in a UTC day, and what an
// account is left with free. A cap that is zero or missing is not "no limit": no
// top-up is made until all four are set.
type MarginTopUpCaps struct {
	MaxTransfer   decimal.Decimal `yaml:"max_transfer_usd" json:"max_transfer_usd"`
	MaxLegDay     decimal.Decimal `yaml:"max_leg_day_usd" json:"max_leg_day_usd"`
	MaxAccountDay decimal.Decimal `yaml:"max_account_day_usd" json:"max_account_day_usd"`
	Reserve       decimal.Decimal `yaml:"reserve_usd" json:"reserve_usd"`
}

// QuoteQualityConfig holds the thresholds used to validate and flag stale
// tickers, funding rates and order books. It is shared by the arbitrage worker
// and the API so both judge quotes by the same policy.
type QuoteQualityConfig struct {
	MaxTickerAge  time.Duration `yaml:"max_ticker_age"`
	MaxFundingAge time.Duration `yaml:"max_funding_age"`
	MaxFutureSkew time.Duration `yaml:"max_future_skew"`
	MaxBookAge    time.Duration `yaml:"max_book_age"`
}

// DefaultMinSymbolInterval is arbitrage_worker.min_symbol_interval when none is
// set.
const DefaultMinSymbolInterval = 100 * time.Millisecond

// DefaultRefreshInterval is arbitrage_worker.refresh_interval when none is set.
const DefaultRefreshInterval = time.Second

// ArbitrageWorkerConfig is what arbitrage-worker is set to (issues #249 and #250).
type ArbitrageWorkerConfig struct {
	// MinSymbolInterval is the least time between two recomputes of one symbol, so
	// that a contract whose quote changes many times a second cannot take the
	// worker's whole loop. A symbol that changed meanwhile waits and is recomputed
	// once, from its newest inputs, when the interval is over. position-manager's
	// spread monitor reads it too (issue #251): it is the least time between two
	// evaluations of one position on the quotes of its legs.
	MinSymbolInterval time.Duration `yaml:"min_symbol_interval"`
	// RefreshInterval is the least time between two writes of a row that nothing
	// but time has changed: a venue that sends its book again, with a later time and
	// the same prices, or the same funding rate fetched again, moves the quote times
	// a row carries and no input. The worker writes such a row once per interval, so
	// that a stored opportunity is never more than this behind the quotes it was
	// made from, which is what max_offer_age_ms reads. A row whose terms changed is
	// written at once, and one that did not change at all is not written again
	// before it.
	RefreshInterval time.Duration `yaml:"refresh_interval"`
}

// MinInterval is MinSymbolInterval, or the default when it is not positive.
func (c ArbitrageWorkerConfig) MinInterval() time.Duration {
	if c.MinSymbolInterval > 0 {
		return c.MinSymbolInterval
	}
	return DefaultMinSymbolInterval
}

// Refresh is RefreshInterval, or the default when it is not positive.
func (c ArbitrageWorkerConfig) Refresh() time.Duration {
	if c.RefreshInterval > 0 {
		return c.RefreshInterval
	}
	return DefaultRefreshInterval
}

// DepthConfig is what the API does with order books (issue #176).
type DepthConfig struct {
	// WarnImpactPct is the impact, in percent from the middle of the book, above
	// which an open preflight warns that a leg is thin. It never refuses an open.
	WarnImpactPct decimal.Decimal `yaml:"warn_impact_pct"`
}

// ToDomain converts the config into a domain.QualityPolicy. Non-positive
// values fall back to the domain defaults.
func (c QuoteQualityConfig) ToDomain() domain.QualityPolicy {
	p := domain.DefaultQualityPolicy()
	if c.MaxTickerAge > 0 {
		p.MaxTickerAge = c.MaxTickerAge
	}
	if c.MaxFundingAge > 0 {
		p.MaxFundingAge = c.MaxFundingAge
	}
	if c.MaxFutureSkew > 0 {
		p.MaxFutureSkew = c.MaxFutureSkew
	}
	if c.MaxBookAge > 0 {
		p.MaxBookAge = c.MaxBookAge
	}
	return p
}

// SecurityConfig holds security-related settings.
type SecurityConfig struct {
	// CredentialsEncryptionKeyBase64 is a base64-encoded 32-byte key for
	// encrypting exchange credentials at rest.
	CredentialsEncryptionKeyBase64 string `yaml:"credentials_encryption_key_base64"`
	// NotificationsEncryptionKeyBase64 is a base64-encoded 32-byte key of its
	// own for the addresses and signing secrets of webhooks, so that notifier,
	// which calls addresses that users typed, never holds the key to exchange
	// credentials (issue #358).
	NotificationsEncryptionKeyBase64 string `yaml:"notifications_encryption_key_base64"`
	// The pair that seals the keys which may move money (issue #384): the api
	// holds the public one and can only seal, wallet-manager the private one.
	// `wallet-manager -generate-key` makes a pair.
	TransferKeysPublicKeyBase64  string `yaml:"transfer_keys_public_key_base64"`
	TransferKeysPrivateKeyBase64 string `yaml:"transfer_keys_private_key_base64"`
}

// AuthConfig holds authentication settings.
type AuthConfig struct {
	// JWTSecret is the HMAC secret used to sign and verify JWT tokens. It has
	// no default: set it with AUTH_JWT_SECRET. Without one, GEMBO_ENV=dev uses
	// a random secret per run (SetEphemeralJWTSecret).
	JWTSecret string        `yaml:"jwt_secret"`
	TokenTTL  time.Duration `yaml:"token_ttl"`
	// AdminJWTSecret signs and verifies the tokens of the admin API (issue
	// #398), and is admin-api's alone: a key of the private API makes no token
	// of the admin one, and the other way round. Set it with
	// AUTH_ADMIN_JWT_SECRET; without one, GEMBO_ENV=dev uses a random secret
	// per run. TokenTTL holds for both.
	AdminJWTSecret string `yaml:"admin_jwt_secret"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Host         string        `yaml:"host"`
	Port         int           `yaml:"port"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
	// WebOrigins are the origins of the browser app that may hold a session with
	// this API (issue #275), such as http://localhost:3000. It has no default:
	// with none the API issues no session cookie and accepts none, and only a
	// bearer token signs a request in. Env override: GEMBO_WEB_ORIGINS
	// (comma-separated). WebOriginList checks them.
	WebOrigins []string `yaml:"web_origins"`
	// BrowserTrading is the browser order switch (issue #396). Off, the default,
	// the API refuses from a browser session whatever sends or arms an order,
	// switches a protection on or ends a pause of trading; a bearer token, which
	// is what gembo signs in with, is not held to it, and pausing always works.
	// Env override: GEMBO_BROWSER_TRADING ("true" or "1" is on).
	BrowserTrading bool `yaml:"browser_trading"`
}

// RedisConfig holds Redis connection settings.
type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
}

// DatabaseConfig holds PostgreSQL connection settings.
type DatabaseConfig struct {
	URL string `yaml:"url"` // postgres://user:password@host:port/dbname?sslmode=disable
}

// ExchangeCfg holds per-exchange settings.
type ExchangeCfg struct {
	ID                  string        `yaml:"id"`
	Enabled             bool          `yaml:"enabled"`
	APIKey              string        `yaml:"api_key"`
	Secret              string        `yaml:"secret"`
	Passphrase          string        `yaml:"passphrase"`
	MarketsPollInterval time.Duration `yaml:"markets_poll_interval"`
	FundingPollInterval time.Duration `yaml:"funding_poll_interval"`
	// MarketFilter replaces the fields of the global market filter it sets, for
	// this exchange: a venue that settles in another asset (Hyperliquid's USDC)
	// would have every contract dropped by the global one.
	MarketFilter MarketFilterConfig `yaml:"market_filter"`
	// BookConnectionBudget is the messages a second that a connection of a
	// venue's per-symbol book streams is planned to carry, so that its contracts
	// are spread over as many connections as keep each under it. Binance only
	// (issue #267); zero is the adapter's default.
	BookConnectionBudget int `yaml:"book_connection_budget"`
}

// PositionManagerConfig holds settings for the position-manager binary.
type PositionManagerConfig struct {
	// Leverage is the default leverage for positions that don't specify their own.
	// Deprecated: prefer per-position leverage in the create request.
	Leverage             int           `yaml:"leverage"`
	MarginMode           string        `yaml:"margin_mode"`
	FundingCheckInterval time.Duration `yaml:"funding_check_interval"`
	// CrossMarginExchanges are the venues whose positions are opened in cross
	// margin whatever MarginMode says, for one that has no other (WhiteBIT, issue
	// #337). The committed configuration names WhiteBIT: a position of a
	// cross-margin leg is backed by the whole of that account. A venue that has
	// no isolated margin and is not named refuses the open before any order is
	// sent.
	CrossMarginExchanges []string `yaml:"cross_margin_exchanges"`
	// ExecutionLogDir is where the execution log (issue #362) is kept, a file a
	// day. Empty: its records go to the process's log only, which rotates.
	ExecutionLogDir string `yaml:"execution_log_dir"`
	// ExecutionLogKeep is how long a day's file is kept; 0 is the default, a
	// year.
	ExecutionLogKeep time.Duration `yaml:"execution_log_keep"`
}

// MarginModeFor is the margin mode a position's leg on a venue is opened in.
func (c PositionManagerConfig) MarginModeFor(exchangeID string) string {
	if slices.Contains(c.CrossMarginExchanges, exchangeID) {
		return "cross"
	}
	return c.MarginMode
}

// MarketFilterConfig controls which markets are included in the data pipeline.
// Empty slices mean "no filter" (include all). The global filter applies to
// every exchange, except for the fields an exchange's own entry sets
// (Config.MarketFilterFor).
type MarketFilterConfig struct {
	QuoteAssets  []string `yaml:"quote_assets"`  // e.g. ["USDT"]
	SettleAssets []string `yaml:"settle_assets"` // e.g. ["USDT"]
	MarketTypes  []string `yaml:"market_types"`  // e.g. ["perpetual"]
}

// MarketFilterFor is the market filter of one exchange: the global one, with the
// fields its own entry sets in place of it.
func (c *Config) MarketFilterFor(exchangeID string) MarketFilterConfig {
	filter := c.MarketFilter
	for _, e := range c.Exchanges {
		if e.ID != exchangeID {
			continue
		}
		if len(e.MarketFilter.QuoteAssets) > 0 {
			filter.QuoteAssets = e.MarketFilter.QuoteAssets
		}
		if len(e.MarketFilter.SettleAssets) > 0 {
			filter.SettleAssets = e.MarketFilter.SettleAssets
		}
		if len(e.MarketFilter.MarketTypes) > 0 {
			filter.MarketTypes = e.MarketFilter.MarketTypes
		}
	}
	return filter
}

// ToDomain converts the YAML/env config into a domain.MarketFilter.
func (c MarketFilterConfig) ToDomain() domain.MarketFilter {
	f := domain.MarketFilter{
		QuoteAssets:  c.QuoteAssets,
		SettleAssets: c.SettleAssets,
	}
	for _, t := range c.MarketTypes {
		f.MarketTypes = append(f.MarketTypes, domain.MarketType(t))
	}
	return f
}

// HooksConfig holds event hook settings.
type HooksConfig struct {
	BullMQ BullMQConfig `yaml:"bullmq"`
}

// BullMQConfig holds BullMQ publisher settings.
type BullMQConfig struct {
	Enabled     bool   `yaml:"enabled"`
	QueuePrefix string `yaml:"queue_prefix"`
}

// LogConfig holds logging settings.
type LogConfig struct {
	Level  string `yaml:"level"`  // debug | info | warn | error
	Format string `yaml:"format"` // json | text
}

// defaults returns a Config populated with sensible defaults.
func defaults() Config {
	return Config{
		Env: EnvProd,
		Auth: AuthConfig{
			TokenTTL: 24 * time.Hour,
		},
		Server: ServerConfig{
			Host:         "0.0.0.0",
			Port:         8080,
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 10 * time.Second,
		},
		AdminAPI: AdminAPIConfig{
			Host: "127.0.0.1",
			Port: 8082,
		},
		Redis: RedisConfig{
			Addr:     "localhost:6379",
			Password: "",
			DB:       0,
		},
		Database: DatabaseConfig{},
		Hooks: HooksConfig{
			BullMQ: BullMQConfig{
				Enabled:     false,
				QueuePrefix: "gembo",
			},
		},
		PositionManager: PositionManagerConfig{
			Leverage:             1,
			MarginMode:           "cross",
			FundingCheckInterval: 5 * time.Minute,
		},
		Log: LogConfig{
			Level:  "info",
			Format: "json",
		},
		OrderGuard:    OrderGuardConfig{Mode: "off"},
		TransferGuard: TransferGuardConfig{Mode: "off"},
		QuoteQuality: QuoteQualityConfig{
			MaxTickerAge:  domain.DefaultMaxTickerAge,
			MaxFundingAge: domain.DefaultMaxFundingAge,
			MaxFutureSkew: domain.DefaultMaxFutureSkew,
			MaxBookAge:    domain.DefaultMaxBookAge,
		},
		Depth:           DepthConfig{WarnImpactPct: domain.DefaultWarnImpactPct},
		ArbitrageWorker: ArbitrageWorkerConfig{MinSymbolInterval: DefaultMinSymbolInterval, RefreshInterval: DefaultRefreshInterval},
	}
}

// Load loads configuration from a YAML file and applies environment variable overrides.
// If path is empty or the file does not exist, only defaults and env vars are used.
func Load(path string) (*Config, error) {
	cfg := defaults()

	if path != "" {
		f, err := os.Open(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("open config %s: %w", path, err)
		}
		if err == nil {
			defer f.Close()
			if err := yaml.NewDecoder(f).Decode(&cfg); err != nil {
				return nil, fmt.Errorf("parse config %s: %w", path, err)
			}
		}
	}

	// Apply environment variable overrides.
	applyEnv(&cfg)

	if err := checkInactive(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// applyEnv overlays environment variables onto cfg.
func applyEnv(cfg *Config) {
	if v := os.Getenv("GEMBO_ENV"); v != "" {
		cfg.Env = Env(v)
	}
	if v := os.Getenv("SERVER_HOST"); v != "" {
		cfg.Server.Host = v
	}
	if v := os.Getenv("SERVER_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = p
		}
	}
	if v := os.Getenv("ADMIN_API_HOST"); v != "" {
		cfg.AdminAPI.Host = v
	}
	if v := os.Getenv("ADMIN_API_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.AdminAPI.Port = p
		}
	}
	if v := os.Getenv("REDIS_ADDR"); v != "" {
		cfg.Redis.Addr = v
	}
	if v := os.Getenv("REDIS_PASSWORD"); v != "" {
		cfg.Redis.Password = v
	}
	if v := os.Getenv("REDIS_DB"); v != "" {
		if db, err := strconv.Atoi(v); err == nil {
			cfg.Redis.DB = db
		}
	}
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		cfg.Log.Level = v
	}
	if v := os.Getenv("LOG_FORMAT"); v != "" {
		cfg.Log.Format = v
	}
	if v := os.Getenv("BULLMQ_ENABLED"); v != "" {
		cfg.Hooks.BullMQ.Enabled = v == "true" || v == "1"
	}
	if v := os.Getenv("BULLMQ_QUEUE_PREFIX"); v != "" {
		cfg.Hooks.BullMQ.QueuePrefix = v
	}
	// EXCHANGES=bybit,okx is the authoritative list of enabled exchanges.
	// When set it acts as an exact filter: exchanges in the list are enabled
	// (added with defaults if absent from YAML), and exchanges NOT in the list
	// are disabled regardless of their YAML setting.
	if v := os.Getenv("EXCHANGES"); v != "" {
		allowed := make(map[string]bool)
		for _, id := range strings.Split(v, ",") {
			id = strings.TrimSpace(id)
			if id != "" {
				allowed[id] = true
			}
		}
		// Disable any YAML-loaded exchange that is not in the allowed set.
		for i := range cfg.Exchanges {
			cfg.Exchanges[i].Enabled = allowed[cfg.Exchanges[i].ID]
		}
		// Add entries for IDs that were not present in YAML at all.
		for id := range allowed {
			found := false
			for _, ex := range cfg.Exchanges {
				if ex.ID == id {
					found = true
					break
				}
			}
			if !found {
				cfg.Exchanges = append(cfg.Exchanges, ExchangeCfg{
					ID:                  id,
					Enabled:             true,
					MarketsPollInterval: 60 * time.Second,
					FundingPollInterval: 60 * time.Second,
				})
			}
		}
	}

	// MARKET_QUOTE_ASSETS=USDT — comma-separated list of allowed quote assets.
	if v := os.Getenv("MARKET_QUOTE_ASSETS"); v != "" {
		cfg.MarketFilter.QuoteAssets = splitCSV(v)
	}
	// MARKET_SETTLE_ASSETS=USDT — comma-separated list of allowed settle assets.
	if v := os.Getenv("MARKET_SETTLE_ASSETS"); v != "" {
		cfg.MarketFilter.SettleAssets = splitCSV(v)
	}
	// MARKET_TYPES=perpetual — comma-separated list of allowed market types.
	if v := os.Getenv("MARKET_TYPES"); v != "" {
		cfg.MarketFilter.MarketTypes = splitCSV(v)
	}

	// Database override.
	if v := os.Getenv("DATABASE_URL"); v != "" {
		cfg.Database.URL = v
	}

	// The browser app's origins (issue #275).
	if v := os.Getenv("GEMBO_WEB_ORIGINS"); v != "" {
		cfg.Server.WebOrigins = splitCSV(v)
	}
	// The browser order switch (issue #396): anything but "true" or "1" is off.
	if v := os.Getenv("GEMBO_BROWSER_TRADING"); v != "" {
		cfg.Server.BrowserTrading = v == "true" || v == "1"
	}

	// Auth overrides.
	if v := os.Getenv("AUTH_JWT_SECRET"); v != "" {
		cfg.Auth.JWTSecret = v
	}
	if v := os.Getenv("AUTH_ADMIN_JWT_SECRET"); v != "" {
		cfg.Auth.AdminJWTSecret = v
	}
	if v := os.Getenv("AUTH_TOKEN_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Auth.TokenTTL = d
		}
	}

	// Quote-quality overrides (Go duration strings, e.g. "10s").
	for env, dst := range map[string]*time.Duration{
		"QUOTE_MAX_TICKER_AGE":  &cfg.QuoteQuality.MaxTickerAge,
		"QUOTE_MAX_FUNDING_AGE": &cfg.QuoteQuality.MaxFundingAge,
		"QUOTE_MAX_FUTURE_SKEW": &cfg.QuoteQuality.MaxFutureSkew,
		"QUOTE_MAX_BOOK_AGE":    &cfg.QuoteQuality.MaxBookAge,
	} {
		if v := os.Getenv(env); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				*dst = d
			}
		}
	}

	if v := os.Getenv("ARBITRAGE_MIN_SYMBOL_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ArbitrageWorker.MinSymbolInterval = d
		}
	}

	if v := os.Getenv("ARBITRAGE_REFRESH_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ArbitrageWorker.RefreshInterval = d
		}
	}

	if v := os.Getenv("DEPTH_WARN_IMPACT_PCT"); v != "" {
		if d, err := decimal.NewFromString(v); err == nil {
			cfg.Depth.WarnImpactPct = d
		}
	}

	if v := os.Getenv("CREDENTIALS_ENCRYPTION_KEY_BASE64"); v != "" {
		cfg.Security.CredentialsEncryptionKeyBase64 = v
	}
	if v := os.Getenv("NOTIFICATIONS_ENCRYPTION_KEY_BASE64"); v != "" {
		cfg.Security.NotificationsEncryptionKeyBase64 = v
	}
	if v := os.Getenv("TRANSFER_KEYS_PUBLIC_KEY_BASE64"); v != "" {
		cfg.Security.TransferKeysPublicKeyBase64 = v
	}
	if v := os.Getenv("TRANSFER_KEYS_PRIVATE_KEY_BASE64"); v != "" {
		cfg.Security.TransferKeysPrivateKeyBase64 = v
	}
	if v := os.Getenv("TRANSFER_GUARD_MODE"); v != "" {
		cfg.TransferGuard.Mode = v
	}
	if v := os.Getenv("TRANSFER_GUARD_INTERNAL_MOVES"); v != "" {
		cfg.TransferGuard.InternalMoves = v == "true" || v == "1"
	}
	if v := os.Getenv("NOTIFICATIONS_ALLOWED_NETWORKS"); v != "" {
		cfg.Notifications.AllowedNetworks = splitCSV(v)
	}

	// The limits of public-api (issue #393).
	for env, dst := range map[string]*int{
		"PUBLIC_API_REQUESTS_PER_MINUTE": &cfg.PublicAPI.RequestsPerMinute,
		"PUBLIC_API_BURST":               &cfg.PublicAPI.Burst,
		"PUBLIC_API_SOCKETS_PER_ADDRESS": &cfg.PublicAPI.SocketsPerAddress,
		"PUBLIC_API_MAX_SOCKETS":         &cfg.PublicAPI.MaxSockets,
	} {
		if v := os.Getenv(env); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	if v := os.Getenv("PUBLIC_API_TRUSTED_PROXIES"); v != "" {
		cfg.PublicAPI.TrustedProxies = splitCSV(v)
	}

	// Exchange credential overrides: <EXCHANGE_ID>_API_KEY, <EXCHANGE_ID>_SECRET, <EXCHANGE_ID>_PASSPHRASE.
	for i := range cfg.Exchanges {
		upper := strings.ToUpper(cfg.Exchanges[i].ID)
		if v := os.Getenv(upper + "_API_KEY"); v != "" {
			cfg.Exchanges[i].APIKey = v
		}
		if v := os.Getenv(upper + "_API_SECRET"); v != "" {
			cfg.Exchanges[i].Secret = v
		}
		if v := os.Getenv(upper + "_API_PASSPHRASE"); v != "" {
			cfg.Exchanges[i].Passphrase = v
		}
	}

	// Order guard overrides. A switch is on only for "true" or "1".
	if v := os.Getenv("ORDER_GUARD_MODE"); v != "" {
		cfg.OrderGuard.Mode = v
	}
	for env, dst := range map[string]*bool{
		"ORDER_GUARD_AUTO_CLOSE":     &cfg.OrderGuard.Automatic.AutoClose,
		"ORDER_GUARD_REBALANCE":      &cfg.OrderGuard.Automatic.Rebalance,
		"ORDER_GUARD_SPREAD_MONITOR": &cfg.OrderGuard.Automatic.SpreadMonitor,
		"ORDER_GUARD_RECONCILE":      &cfg.OrderGuard.Automatic.Reconcile,
		"ORDER_GUARD_ARMED_ENTRY":    &cfg.OrderGuard.Automatic.ArmedEntry,
		"ORDER_GUARD_EXIT_ORDER":     &cfg.OrderGuard.Automatic.ExitOrder,
		"ORDER_GUARD_MARGIN_TOPUP":   &cfg.OrderGuard.Automatic.MarginTopUp,
		"ORDER_GUARD_MARGIN_CLOSE":   &cfg.OrderGuard.Automatic.MarginClose,
	} {
		if v := os.Getenv(env); v != "" {
			*dst = v == "true" || v == "1"
		}
	}

	// Trader overrides.
	if v := os.Getenv("TRADER_LEVERAGE"); v != "" {
		if l, err := strconv.Atoi(v); err == nil {
			cfg.PositionManager.Leverage = l
		}
	}
	if v := os.Getenv("TRADER_MARGIN_MODE"); v != "" {
		cfg.PositionManager.MarginMode = v
	}
	if v := os.Getenv("TRADER_CROSS_MARGIN_EXCHANGES"); v != "" {
		// "none" names no venue: an empty variable keeps the file's list.
		cfg.PositionManager.CrossMarginExchanges = slices.DeleteFunc(splitCSV(v),
			func(id string) bool { return id == "none" })
	}
	if v := os.Getenv("TRADER_EXECUTION_LOG_DIR"); v != "" {
		cfg.PositionManager.ExecutionLogDir = v
	}
	if v := os.Getenv("TRADER_FUNDING_CHECK_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.PositionManager.FundingCheckInterval = d
		}
	}
}

// Addr returns the server listen address as "host:port".
func (c *ServerConfig) Addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// ExchangeByID returns the ExchangeCfg for the given ID, or a zero value if not found.
func (c *Config) ExchangeByID(id string) (ExchangeCfg, bool) {
	for _, e := range c.Exchanges {
		if e.ID == id {
			return e, true
		}
	}
	return ExchangeCfg{}, false
}

// splitCSV splits a comma-separated string into trimmed, non-empty tokens.
func splitCSV(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		v = strings.TrimSpace(v)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}
