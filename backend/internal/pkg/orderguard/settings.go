package orderguard

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/zeroclap/gembo/internal/config"
)

// Mode says whether anything is sent at all.
type Mode string

const (
	ModeOff    Mode = "off"     // nothing is sent
	ModeDryRun Mode = "dry_run" // nothing is sent; what would be is recorded
	ModeLive   Mode = "live"
)

// ParseMode reads a configured mode. Empty is off.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case "":
		return ModeOff, nil
	case ModeOff, ModeDryRun, ModeLive:
		return m, nil
	}
	return "", fmt.Errorf("order guard mode must be %s, %s or %s, not %q", ModeOff, ModeDryRun, ModeLive, s)
}

// Path says what is sending a call.
type Path string

const (
	PathOperator      Path = "operator" // someone asked for it; it has no switch
	PathAutoClose     Path = "auto_close"
	PathRebalance     Path = "rebalance"
	PathSpreadMonitor Path = "spread_monitor"
	PathReconcile     Path = "reconcile"
	PathArmedEntry    Path = "armed_entry" // position-manager entering an armed deal (issue #216)
	// PathExitOrder is position-manager closing by the exit rules of a work
	// order (issue #362). What it sends only reduces.
	PathExitOrder Path = "exit_order"
	// PathMarginTopUp is position-manager adding margin to a leg by itself
	// (issue #377). What it sends is capped as ApproveTopUp says.
	PathMarginTopUp Path = "margin_topup"
	// PathMarginClose is position-manager closing a pair before a venue takes
	// one of its legs (issue #379). What it sends only reduces.
	PathMarginClose Path = "margin_close"
)

type pathsKey struct{}

// WithPath adds a path to the ones ctx already comes from. Every one of them
// has to be switched on: an auto-close that reconciliation runs needs both.
func WithPath(ctx context.Context, p Path) context.Context {
	paths := pathsFrom(ctx)
	if slices.Contains(paths, p) {
		return ctx
	}
	return context.WithValue(ctx, pathsKey{}, append(slices.Clip(paths), p))
}

// Paths returns the paths ctx comes from, in the order they were added.
func Paths(ctx context.Context) []Path { return slices.Clone(pathsFrom(ctx)) }

func pathsFrom(ctx context.Context) []Path {
	paths, _ := ctx.Value(pathsKey{}).([]Path)
	return paths
}

// Settings is what a Guard enforces. position-manager publishes its own, so that
// the api shows what is enforced rather than what the api itself is configured
// with.
type Settings struct {
	Env       config.Env            `json:"env"`
	Mode      Mode                  `json:"mode"`
	Automatic config.AutomaticPaths `json:"automatic"`
	Caps      config.OrderCaps      `json:"caps"`
}

// SettingsFrom reads the settings of the configuration's environment.
func SettingsFrom(c *config.Config) (Settings, error) {
	mode, err := ParseMode(c.OrderGuard.Mode)
	if err != nil {
		return Settings{}, err
	}
	caps := c.OrderGuard.Caps[c.Env]
	if caps.MaxOrderNotional.IsNegative() || caps.MaxLegNotional.IsNegative() ||
		caps.MaxVenueGrossNotional.IsNegative() || caps.MaxDailyRealizedLoss.IsNegative() ||
		caps.MaxOpenPositions < 0 || caps.MaxLeverage < 0 || anyNegative(caps.MarginTopUp) {
		return Settings{}, fmt.Errorf("order guard caps for %s must not be negative", c.Env)
	}
	// With no margin mode position-manager never tells a venue the leverage, so
	// a position would run at whatever the account was left at.
	if mode == ModeLive && c.PositionManager.MarginMode == "" {
		return Settings{}, errors.New("order guard mode live needs trader.margin_mode: without it no leverage is set on the venues")
	}
	return Settings{Env: c.Env, Mode: mode, Automatic: c.OrderGuard.Automatic, Caps: caps}, nil
}

// MissingCaps names the caps that are not set. While any is missing, nothing
// that opens or increases exposure is approved.
func MissingCaps(c config.OrderCaps) []Rule {
	var out []Rule
	for _, cap := range []struct {
		rule Rule
		set  bool
	}{
		{RuleOrderNotional, c.MaxOrderNotional.IsPositive()},
		{RuleLegNotional, c.MaxLegNotional.IsPositive()},
		{RuleVenueGross, c.MaxVenueGrossNotional.IsPositive()},
		{RuleOpenPositions, c.MaxOpenPositions > 0},
		{RuleLeverage, c.MaxLeverage > 0},
		{RuleDailyLoss, c.MaxDailyRealizedLoss.IsPositive()},
	} {
		if !cap.set {
			out = append(out, cap.rule)
		}
	}
	return out
}

func (s Settings) enabled(p Path) bool {
	switch p {
	case PathOperator:
		return true
	case PathAutoClose:
		return s.Automatic.AutoClose
	case PathRebalance:
		return s.Automatic.Rebalance
	case PathSpreadMonitor:
		return s.Automatic.SpreadMonitor
	case PathReconcile:
		return s.Automatic.Reconcile
	case PathArmedEntry:
		return s.Automatic.ArmedEntry
	case PathExitOrder:
		return s.Automatic.ExitOrder
	case PathMarginTopUp:
		return s.Automatic.MarginTopUp
	case PathMarginClose:
		return s.Automatic.MarginClose
	}
	return false
}

func anyNegative(c config.MarginTopUpCaps) bool {
	return c.MaxTransfer.IsNegative() || c.MaxLegDay.IsNegative() || c.MaxAccountDay.IsNegative() ||
		c.Reserve.IsNegative()
}
