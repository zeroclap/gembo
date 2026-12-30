package gembocli

// The levels at which the operator is told that a leg is close to liquidation
// (issue #360). position-manager watches the legs and puts the warnings in the
// inbox; this command only shows and sets the levels.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/shopspring/decimal"
)

const liquidationWarningsPath = "/v1/liquidation-warnings"

const liquidationWarningsDescription = `
position-manager watches the legs of your open positions and puts a warning in
the inbox when one gets close to liquidation (position.liquidation_near), once for
each level. With no flag this shows your levels. -warn and -urgent set them, in
percent of the price that is left before the venue takes the leg; a level you do
not name stays as it is.

The levels are those of a leg at up to 2x, and of a leg on cross margin. At more
than 2x they are smaller in proportion to the leverage, since such a leg starts
closer to liquidation. A leg is told about at -warn, again as urgent at -urgent,
and once more at half of -urgent. A warning sends no order and adds no margin.
`

func (a *app) liquidationWarnings(ctx context.Context, args []string) error {
	var warn, urgent string
	fs := a.flags("notifications liquidation-warnings",
		"gembo notifications liquidation-warnings [-warn PCT] [-urgent PCT]", liquidationWarningsDescription)
	fs.StringVar(&warn, "warn", "", "the distance to liquidation, in percent, at which a leg is told about first")
	fs.StringVar(&urgent, "urgent", "", "the distance at which it is told about again, as urgent")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("notifications liquidation-warnings takes flags only, not %q", rest[0])
	}
	var newWarn, newUrgent *decimal.Decimal
	for _, f := range []struct {
		name, value string
		into        **decimal.Decimal
	}{{"warn", warn, &newWarn}, {"urgent", urgent, &newUrgent}} {
		if !flagSet(fs, f.name) {
			continue
		}
		pct, err := decimal.NewFromString(strings.TrimSuffix(strings.TrimSpace(f.value), "%"))
		if err != nil {
			return usagef("-%s %q is not a number of percent", f.name, f.value)
		}
		*f.into = &pct
	}

	if newWarn == nil && newUrgent == nil {
		raw, settings, err := a.readLiquidationWarnings(ctx)
		if err != nil {
			return err
		}
		if a.asJSON {
			return a.emit(raw)
		}
		source := ""
		if settings.Default {
			source = " (the levels everyone starts with)"
		}
		a.printf("Liquidation warnings on %s: %s%s.\n", a.target, levelsText(settings.LiquidationLevels), source)
		a.println("A leg at more than 2x is told about at smaller distances, in proportion to its leverage.")
		return nil
	}

	var levels LiquidationLevels
	if newWarn == nil || newUrgent == nil {
		// Both are sent: the one not named is the one stored.
		_, settings, err := a.readLiquidationWarnings(ctx)
		if err != nil {
			return err
		}
		levels = settings.LiquidationLevels
	}
	if newWarn != nil {
		levels.WarnPct = *newWarn
	}
	if newUrgent != nil {
		levels.UrgentPct = *newUrgent
	}
	raw, err := a.call(ctx, http.MethodPut, liquidationWarningsPath, nil, levels)
	if err != nil {
		return fmt.Errorf("set the levels: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var set LiquidationLevelSettings
	if err := json.Unmarshal(raw, &set); err != nil {
		return fmt.Errorf("read the levels: %w", err)
	}
	a.printf("Set liquidation warnings on %s: %s.\n", a.target, levelsText(set.LiquidationLevels))
	return nil
}

func (a *app) readLiquidationWarnings(ctx context.Context) (json.RawMessage, LiquidationLevelSettings, error) {
	var settings LiquidationLevelSettings
	raw, err := a.call(ctx, http.MethodGet, liquidationWarningsPath, nil, nil)
	if err != nil {
		return nil, settings, fmt.Errorf("read the levels: %w", err)
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil, settings, fmt.Errorf("read the levels: %w", err)
	}
	return raw, settings, nil
}

func levelsText(l LiquidationLevels) string {
	return fmt.Sprintf("warn at %s%% and under, urgent at %s%% and under", l.WarnPct, l.UrgentPct)
}
