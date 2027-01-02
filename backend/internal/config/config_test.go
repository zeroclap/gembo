package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeroclap/gembo/internal/domain"
)

// setenv sets environment variables for the duration of a test and restores
// them via t.Cleanup so parallel tests are not affected.
func setenv(t *testing.T, kvs map[string]string) {
	t.Helper()
	for k, v := range kvs {
		t.Setenv(k, v)
	}
}

// TestExchangesEnvFiltersYAML verifies that EXCHANGES acts as an authoritative
// filter: exchanges present in YAML but absent from the env var are disabled.
func TestExchangesEnvFiltersYAML(t *testing.T) {
	// Simulate a YAML that has bybit + okx both enabled.
	base := func() Config {
		return Config{
			Exchanges: []ExchangeCfg{
				{ID: "bybit", Enabled: true},
				{ID: "okx", Enabled: true},
			},
		}
	}

	t.Run("subset disables unlisted", func(t *testing.T) {
		setenv(t, map[string]string{"EXCHANGES": "bybit"})
		cfg := base()
		applyEnv(&cfg)

		for _, ex := range cfg.Exchanges {
			switch ex.ID {
			case "bybit":
				if !ex.Enabled {
					t.Errorf("bybit should be enabled")
				}
			case "okx":
				if ex.Enabled {
					t.Errorf("okx should be disabled when not in EXCHANGES")
				}
			}
		}
	})

	t.Run("new id added with defaults", func(t *testing.T) {
		setenv(t, map[string]string{"EXCHANGES": "bybit,binance"})
		cfg := base()
		applyEnv(&cfg)

		found := false
		for _, ex := range cfg.Exchanges {
			if ex.ID == "binance" {
				found = true
				if !ex.Enabled {
					t.Errorf("binance should be enabled")
				}
			}
			if ex.ID == "okx" && ex.Enabled {
				t.Errorf("okx should be disabled when not in EXCHANGES")
			}
		}
		if !found {
			t.Errorf("binance not added to exchange list")
		}
	})

	t.Run("all listed exchanges enabled", func(t *testing.T) {
		setenv(t, map[string]string{"EXCHANGES": "bybit,okx"})
		cfg := base()
		applyEnv(&cfg)

		for _, ex := range cfg.Exchanges {
			if !ex.Enabled {
				t.Errorf("exchange %q should be enabled", ex.ID)
			}
		}
	})

	t.Run("unset EXCHANGES leaves YAML untouched", func(t *testing.T) {
		// Do NOT set EXCHANGES — ensure env from other tests doesn't bleed in.
		t.Setenv("EXCHANGES", "")
		cfg := base()
		applyEnv(&cfg)

		for _, ex := range cfg.Exchanges {
			if !ex.Enabled {
				t.Errorf("exchange %q should remain enabled when EXCHANGES is unset", ex.ID)
			}
		}
	})
}

func TestDepthWarnImpactConfig(t *testing.T) {
	for name, tc := range map[string]struct{ env, want string }{
		"default":            {"", "0.5"},
		"env override":       {"1.25", "1.25"},
		"not a number stays": {"a lot", "0.5"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DEPTH_WARN_IMPACT_PCT", tc.env)
			cfg := defaults()
			applyEnv(&cfg)
			if got := cfg.Depth.WarnImpactPct.String(); got != tc.want {
				t.Errorf("warn_impact_pct = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestQuoteQualityConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := defaults()
		if got := cfg.QuoteQuality.ToDomain(); got != domain.DefaultQualityPolicy() {
			t.Errorf("policy = %+v, want defaults", got)
		}
	})

	t.Run("env override", func(t *testing.T) {
		setenv(t, map[string]string{
			"QUOTE_MAX_TICKER_AGE":  "3s",
			"QUOTE_MAX_FUNDING_AGE": "90s",
			"QUOTE_MAX_FUTURE_SKEW": "bogus", // ignored
			"QUOTE_MAX_BOOK_AGE":    "2m",
		})
		cfg := defaults()
		applyEnv(&cfg)
		got := cfg.QuoteQuality.ToDomain()
		if got.MaxTickerAge != 3*time.Second || got.MaxFundingAge != 90*time.Second {
			t.Errorf("policy = %+v", got)
		}
		if got.MaxBookAge != 2*time.Minute {
			t.Errorf("MaxBookAge = %v, want 2m", got.MaxBookAge)
		}
		if got.MaxFutureSkew != domain.DefaultMaxFutureSkew {
			t.Errorf("MaxFutureSkew = %v, want default", got.MaxFutureSkew)
		}
	})

	t.Run("non-positive falls back to defaults", func(t *testing.T) {
		if got := (QuoteQualityConfig{}).ToDomain(); got != domain.DefaultQualityPolicy() {
			t.Errorf("policy = %+v, want defaults", got)
		}
	})
}

func TestArbitrageWorkerConfig(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		cfg := defaults()
		if got := cfg.ArbitrageWorker.MinInterval(); got != 100*time.Millisecond {
			t.Errorf("min_symbol_interval = %v, want 100ms", got)
		}
	})

	t.Run("env override", func(t *testing.T) {
		setenv(t, map[string]string{"ARBITRAGE_MIN_SYMBOL_INTERVAL": "250ms"})
		cfg := defaults()
		applyEnv(&cfg)
		if got := cfg.ArbitrageWorker.MinInterval(); got != 250*time.Millisecond {
			t.Errorf("min_symbol_interval = %v, want 250ms", got)
		}
	})

	t.Run("an unreadable value is ignored", func(t *testing.T) {
		setenv(t, map[string]string{"ARBITRAGE_MIN_SYMBOL_INTERVAL": "bogus"})
		cfg := defaults()
		applyEnv(&cfg)
		if got := cfg.ArbitrageWorker.MinInterval(); got != DefaultMinSymbolInterval {
			t.Errorf("min_symbol_interval = %v, want the default", got)
		}
	})

	t.Run("a value that is not positive is the default", func(t *testing.T) {
		if got := (ArbitrageWorkerConfig{MinSymbolInterval: -time.Second}).MinInterval(); got != DefaultMinSymbolInterval {
			t.Errorf("min_symbol_interval = %v, want the default", got)
		}
	})

	t.Run("the committed config sets the default", func(t *testing.T) {
		cfg, err := Load("../../configs/config.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ArbitrageWorker.MinSymbolInterval; got != DefaultMinSymbolInterval {
			t.Errorf("configs/config.yaml sets min_symbol_interval to %v, want %v", got, DefaultMinSymbolInterval)
		}
		if got := cfg.ArbitrageWorker.RefreshInterval; got != DefaultRefreshInterval {
			t.Errorf("configs/config.yaml sets refresh_interval to %v, want %v", got, DefaultRefreshInterval)
		}
	})
}

func TestArbitrageWorkerRefreshInterval(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		cfg := defaults()
		if got := cfg.ArbitrageWorker.Refresh(); got != time.Second {
			t.Errorf("refresh_interval = %v, want 1s", got)
		}
	})

	t.Run("env override", func(t *testing.T) {
		setenv(t, map[string]string{"ARBITRAGE_REFRESH_INTERVAL": "500ms"})
		cfg := defaults()
		applyEnv(&cfg)
		if got := cfg.ArbitrageWorker.Refresh(); got != 500*time.Millisecond {
			t.Errorf("refresh_interval = %v, want 500ms", got)
		}
	})

	t.Run("an unreadable value is ignored", func(t *testing.T) {
		setenv(t, map[string]string{"ARBITRAGE_REFRESH_INTERVAL": "bogus"})
		cfg := defaults()
		applyEnv(&cfg)
		if got := cfg.ArbitrageWorker.Refresh(); got != DefaultRefreshInterval {
			t.Errorf("refresh_interval = %v, want the default", got)
		}
	})

	t.Run("a value that is not positive is the default", func(t *testing.T) {
		if got := (ArbitrageWorkerConfig{RefreshInterval: -time.Second}).Refresh(); got != DefaultRefreshInterval {
			t.Errorf("refresh_interval = %v, want the default", got)
		}
	})
}

// A venue's book connection budget is read from the exchange's own entry
// (issue #267), and left at zero, which means the adapter's default, when unset.
func TestBookConnectionBudgetConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "exchanges:\n  - id: binance\n    enabled: true\n    book_connection_budget: 1500\n  - id: bybit\n    enabled: true\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]int{}
	for _, e := range cfg.Exchanges {
		got[e.ID] = e.BookConnectionBudget
	}
	if got["binance"] != 1500 || got["bybit"] != 0 {
		t.Errorf("budgets = %v, want binance 1500 and bybit 0", got)
	}
	committed, err := Load("../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range committed.Exchanges {
		if e.BookConnectionBudget != 0 {
			t.Errorf("configs/config.yaml sets %s's book_connection_budget to %d; the default is the adapter's", e.ID, e.BookConnectionBudget)
		}
	}
}

// An exchange's own market filter replaces the global one for that exchange
// only; the committed configuration gives Hyperliquid, whose contracts are
// settled in USDC and priced in USDT or USDC, one of its own.
func TestMarketFilterFor(t *testing.T) {
	cfg, err := Load("../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]struct{ quote, settle []string }{
		"bybit":       {[]string{"USDT"}, []string{"USDT"}},
		"hyperliquid": {[]string{"USDT", "USDC"}, []string{"USDC"}},
		"nosuch":      {[]string{"USDT"}, []string{"USDT"}},
	} {
		f := cfg.MarketFilterFor(id)
		if !slices.Equal(f.QuoteAssets, want.quote) || !slices.Equal(f.SettleAssets, want.settle) {
			t.Errorf("%s: quote %v settle %v, want %v %v", id, f.QuoteAssets, f.SettleAssets, want.quote, want.settle)
		}
	}
}

// A venue is opened in cross margin only when it is named. The committed file
// names WhiteBIT, and "none" in the environment takes that back.
func TestCrossMarginExchangesConfig(t *testing.T) {
	cfg := defaults()
	cfg.PositionManager.MarginMode = "isolated"
	t.Setenv("TRADER_CROSS_MARGIN_EXCHANGES", "")
	applyEnv(&cfg)
	if got := cfg.PositionManager.MarginModeFor("whitebit"); got != "isolated" {
		t.Errorf("unnamed: %s", got)
	}
	t.Setenv("TRADER_CROSS_MARGIN_EXCHANGES", " whitebit , ")
	applyEnv(&cfg)
	if got := cfg.PositionManager.CrossMarginExchanges; !slices.Equal(got, []string{"whitebit"}) {
		t.Errorf("named = %q", got)
	}
	if got, other := cfg.PositionManager.MarginModeFor("whitebit"), cfg.PositionManager.MarginModeFor("okx"); got != "cross" || other != "isolated" {
		t.Errorf("whitebit %s, okx %s", got, other)
	}
	t.Setenv("TRADER_CROSS_MARGIN_EXCHANGES", "none")
	applyEnv(&cfg)
	if got := cfg.PositionManager.MarginModeFor("whitebit"); got != "isolated" {
		t.Errorf("none: %s", got)
	}

	raw, err := os.ReadFile("../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var file Config
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if got := file.PositionManager.CrossMarginExchanges; !slices.Equal(got, []string{"whitebit"}) {
		t.Errorf("committed file names %q", got)
	}
}

func TestLoadEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("env: dev\nEnv: dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for set, want := range map[string]Env{"": EnvProd, "dev": EnvDev, "ci": EnvCI, "prod": EnvProd} {
		t.Setenv("GEMBO_ENV", set)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Env != want {
			t.Errorf("GEMBO_ENV=%q: Env = %q, want %q (the file must not set it)", set, cfg.Env, want)
		}
	}
}

func TestLoadHasNoDefaultJWTSecret(t *testing.T) {
	t.Setenv("AUTH_JWT_SECRET", "")
	for _, env := range []string{"", "dev", "ci", "prod"} {
		t.Setenv("GEMBO_ENV", env)
		cfg, err := Load("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Auth.JWTSecret != "" {
			t.Errorf("GEMBO_ENV=%q: JWT secret = %q, want none", env, cfg.Auth.JWTSecret)
		}
	}
}
