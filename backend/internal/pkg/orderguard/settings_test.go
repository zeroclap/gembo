package orderguard_test

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

func TestSettingsFrom(t *testing.T) {
	base := func() *config.Config {
		c := &config.Config{Env: config.EnvCI}
		c.OrderGuard.Mode = "live"
		c.OrderGuard.Caps = map[config.Env]config.OrderCaps{config.EnvCI: proposed().Caps}
		c.PositionManager.MarginMode = "isolated"
		return c
	}

	s, err := orderguard.SettingsFrom(base())
	if err != nil {
		t.Fatalf("SettingsFrom: %v", err)
	}
	if s.Mode != orderguard.ModeLive || s.Env != config.EnvCI || len(orderguard.MissingCaps(s.Caps)) != 0 {
		t.Errorf("settings %+v", s)
	}

	t.Run("an environment with no profile has no caps", func(t *testing.T) {
		c := base()
		c.Env = config.EnvProd
		s, err := orderguard.SettingsFrom(c)
		if err != nil {
			t.Fatalf("SettingsFrom: %v", err)
		}
		if got := orderguard.MissingCaps(s.Caps); len(got) != 6 {
			t.Errorf("missing caps %v, want all six", got)
		}
	})

	t.Run("no mode is off", func(t *testing.T) {
		c := base()
		c.OrderGuard.Mode = ""
		s, err := orderguard.SettingsFrom(c)
		if err != nil || s.Mode != orderguard.ModeOff {
			t.Errorf("mode %q, err %v; want off", s.Mode, err)
		}
	})

	refused := map[string]struct {
		set  func(*config.Config)
		want string
	}{
		"unknown mode": {func(c *config.Config) { c.OrderGuard.Mode = "on" }, "mode must be"},
		"negative cap": {
			func(c *config.Config) {
				caps := proposed().Caps
				caps.MaxLegNotional = decimal.NewFromInt(-1)
				c.OrderGuard.Caps[config.EnvCI] = caps
			},
			"negative",
		},
		"live without a margin mode": {
			func(c *config.Config) { c.PositionManager.MarginMode = "" },
			"margin_mode",
		},
	}
	for name, tt := range refused {
		t.Run(name, func(t *testing.T) {
			c := base()
			tt.set(c)
			if _, err := orderguard.SettingsFrom(c); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err %v, want one mentioning %q", err, tt.want)
			}
		})
	}
}
