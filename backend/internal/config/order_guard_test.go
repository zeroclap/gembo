package config

import (
	"os"
	"path/filepath"
	"testing"
)

// These tests are for the order guard's configuration (issue #66).

// The committed config opens nothing: mode off, every automatic path off, and
// caps for ci only. The owner confirmed the ci values (issues #66, #246).
func TestCommittedOrderGuardConfig(t *testing.T) {
	cfg, err := Load("../../configs/config.yaml")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	g := cfg.OrderGuard
	if g.Mode != "off" {
		t.Errorf("mode %q, want off", g.Mode)
	}
	if g.Automatic != (AutomaticPaths{}) {
		t.Errorf("automatic %+v, want every path off", g.Automatic)
	}
	ci := g.Caps[EnvCI]
	for _, c := range []struct{ name, got, want string }{
		{"max_order_notional_usd", ci.MaxOrderNotional.String(), "12"},
		{"max_leg_notional_usd", ci.MaxLegNotional.String(), "15"},
		{"max_venue_gross_notional_usd", ci.MaxVenueGrossNotional.String(), "20"},
		{"max_daily_realized_loss_usd", ci.MaxDailyRealizedLoss.String(), "10"},
	} {
		if c.got != c.want {
			t.Errorf("ci %s = %s, want %s", c.name, c.got, c.want)
		}
	}
	if ci.MaxLeverage != 2 || ci.MaxOpenPositions != 2 {
		t.Errorf("ci leverage %d and positions %d, want 2 and 2", ci.MaxLeverage, ci.MaxOpenPositions)
	}
	for _, env := range []Env{EnvProd, EnvDev} {
		if _, ok := g.Caps[env]; ok {
			t.Errorf("a %s cap profile is committed", env)
		}
	}
}

func TestOrderGuardIsOffWithoutAConfigFile(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.OrderGuard.Mode != "off" || cfg.OrderGuard.Automatic != (AutomaticPaths{}) || len(cfg.OrderGuard.Caps) != 0 {
		t.Errorf("order guard %+v, want off with no caps", cfg.OrderGuard)
	}
}

func TestOrderGuardEnvOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "order_guard:\n  automatic:\n    auto_close: true\n    rebalance: true\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORDER_GUARD_MODE", "dry_run")
	t.Setenv("ORDER_GUARD_AUTO_CLOSE", "false")
	t.Setenv("ORDER_GUARD_REBALANCE", "")
	t.Setenv("ORDER_GUARD_SPREAD_MONITOR", "1")
	t.Setenv("ORDER_GUARD_RECONCILE", "yes") // not "true" or "1": off
	t.Setenv("ORDER_GUARD_ARMED_ENTRY", "true")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.OrderGuard.Mode != "dry_run" {
		t.Errorf("mode %q, want dry_run", cfg.OrderGuard.Mode)
	}
	want := AutomaticPaths{Rebalance: true, SpreadMonitor: true, ArmedEntry: true}
	if cfg.OrderGuard.Automatic != want {
		t.Errorf("automatic %+v, want %+v", cfg.OrderGuard.Automatic, want)
	}
}
