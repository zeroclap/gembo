package gembocli

// How near its limit a figure of an entry or exit rule must be for the operator
// to be told that the rule is close (issue #371). position-manager watches the
// orders and puts the messages in the inbox; this command only shows and sets
// the distances.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/shopspring/decimal"
)

const ruleWarningsPath = "/v1/rule-warnings"

const ruleWarningsDescription = `
While a deal is entered or exited by rules, position-manager puts in the inbox
that it happened (deal.entry_ended, deal.exit_ended, position.closed), that
something other than the market holds it (deal.stuck), and, once you set a
distance here, that a rule is close (deal.rule_close), once for each approach.

With no flag this shows your distances. -funding is in points of APR, for the
funding_apr, funding_8h and net_apr figures; -spread is in points of the spread's
percentage. A rule is close when each of its conditions holds or is within the
distance of its limit, and at least one does not hold yet. A distance you do not
name stays as it is; "off" removes it. A warning sends no order.
`

// distanceOff removes a distance.
const distanceOff = "off"

func (a *app) ruleWarnings(ctx context.Context, args []string) error {
	var funding, spread string
	fs := a.flags("notifications rule-warnings",
		"gembo notifications rule-warnings [-funding PCT|off] [-spread PCT|off]", ruleWarningsDescription)
	fs.StringVar(&funding, "funding", "", "how near, in points of APR, a funding figure must be to its limit")
	fs.StringVar(&spread, "spread", "", "how near, in points of percent, the spread must be to its limit")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("notifications rule-warnings takes flags only, not %q", rest[0])
	}
	var set []func(*RuleWarningDistances)
	for _, f := range []struct {
		name, value string
		into        func(*RuleWarningDistances) *decimal.NullDecimal
	}{
		{"funding", funding, func(d *RuleWarningDistances) *decimal.NullDecimal { return &d.FundingAPRPct }},
		{"spread", spread, func(d *RuleWarningDistances) *decimal.NullDecimal { return &d.SpreadPct }},
	} {
		if !flagSet(fs, f.name) {
			continue
		}
		var value decimal.NullDecimal
		if text := strings.TrimSpace(f.value); !strings.EqualFold(text, distanceOff) {
			pct, err := decimal.NewFromString(strings.TrimSuffix(text, "%"))
			if err != nil {
				return usagef("-%s %q is not a number of percent or %q", f.name, f.value, distanceOff)
			}
			value = decimal.NewNullDecimal(pct)
		}
		into := f.into
		set = append(set, func(d *RuleWarningDistances) { *into(d) = value })
	}

	if len(set) == 0 {
		raw, d, err := a.readRuleWarnings(ctx)
		if err != nil {
			return err
		}
		if a.asJSON {
			return a.emit(raw)
		}
		a.printf("Rule warnings on %s: %s\n", a.target, distancesText(d))
		return nil
	}

	var d RuleWarningDistances
	if len(set) < 2 {
		// Both are sent: the one not named is the one stored.
		if _, d, err = a.readRuleWarnings(ctx); err != nil {
			return err
		}
	}
	for _, apply := range set {
		apply(&d)
	}
	raw, err := a.call(ctx, http.MethodPut, ruleWarningsPath, nil, d)
	if err != nil {
		return fmt.Errorf("set the distances: %w", err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var stored RuleWarningDistances
	if err := json.Unmarshal(raw, &stored); err != nil {
		return fmt.Errorf("read the distances: %w", err)
	}
	a.printf("Set rule warnings on %s: %s\n", a.target, distancesText(stored))
	return nil
}

func (a *app) readRuleWarnings(ctx context.Context) (json.RawMessage, RuleWarningDistances, error) {
	var d RuleWarningDistances
	raw, err := a.call(ctx, http.MethodGet, ruleWarningsPath, nil, nil)
	if err != nil {
		return nil, d, fmt.Errorf("read the distances: %w", err)
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, d, fmt.Errorf("read the distances: %w", err)
	}
	return raw, d, nil
}

func distancesText(d RuleWarningDistances) string {
	var parts []string
	if d.FundingAPRPct.Valid {
		parts = append(parts, fmt.Sprintf("funding within %s points of APR", d.FundingAPRPct.Decimal))
	}
	if d.SpreadPct.Valid {
		parts = append(parts, fmt.Sprintf("spread within %s points", d.SpreadPct.Decimal))
	}
	if len(parts) == 0 {
		return "none, so you are not told that a rule is close. Set them with -funding and -spread."
	}
	return "you are told that a rule is close with " + strings.Join(parts, " and ") + " of its limit."
}
