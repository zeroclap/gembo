package domain

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func cond(f Figure, op RuleOp, limit string) Condition {
	return Condition{Figure: f, Op: op, Limit: decimal.RequireFromString(limit)}
}

func rule(c ...Condition) Rule { return Rule{Conditions: c} }

func figures(funding, spread string) Figures {
	f := Figures{FigureFundingAPR: Unknown("funding_old"), FigureSpread: Unknown("quotes_old")}
	if funding != "" {
		f[FigureFundingAPR] = Known(decimal.RequireFromString(funding))
	}
	if spread != "" {
		f[FigureSpread] = Known(decimal.RequireFromString(spread))
	}
	return f
}

func TestARuleIsAllItsConditionsAndAnyRuleIsEnough(t *testing.T) {
	entry := rule(cond(FigureFundingAPR, OpAbove, "5"), cond(FigureSpread, OpAbove, "1"))
	for _, c := range []struct {
		funding, spread string
		want            bool
	}{
		{"6", "1.1", true}, {"5", "1.1", false}, {"6", "1", false}, {"", "2", false}, {"6", "", false},
	} {
		if got := entry.Met(figures(c.funding, c.spread)); got != c.want {
			t.Errorf("%s at funding %q spread %q = %v, want %v", entry, c.funding, c.spread, got, c.want)
		}
	}
	exit := []Rule{rule(cond(FigureSpread, OpBelow, "0")), rule(cond(FigureFundingAPR, OpAtMost, "0"))}
	for _, c := range []struct {
		funding, spread string
		want            int
	}{
		{"3", "-0.1", 0}, {"0", "1", 1}, {"3", "0", -1}, {"", "", -1}, {"", "-1", 0},
	} {
		if got := FirstMet(exit, figures(c.funding, c.spread)); got != c.want {
			t.Errorf("funding %q spread %q: rule %d, want %d", c.funding, c.spread, got, c.want)
		}
	}
	if (Rule{}).Met(figures("1", "1")) {
		t.Error("a rule with no condition holds")
	}
}

func TestAnUnknownFigureSaysWhy(t *testing.T) {
	value, why, met := cond(FigureSpread, OpBelow, "0").Judge(figures("1", ""))
	if value.Valid || why != "quotes_old" || met {
		t.Errorf("= %v %q %v", value, why, met)
	}
	if _, why, met := cond(FigureNetAPR, OpAbove, "0").Judge(figures("1", "1")); why != "not_read" || met {
		t.Errorf("a figure that was not read = %q %v", why, met)
	}
}

func TestValidateRules(t *testing.T) {
	ok := []Rule{rule(cond(FigureFundingAPR, OpAbove, "5"), cond(FigureSpread, OpAbove, "1"))}
	if err := ValidateRules(ok, false); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		rules []Rule
		exit  bool
		want  string
	}{
		"none":            {nil, false, "no rule"},
		"empty rule":      {[]Rule{{}}, false, "no condition"},
		"figure":          {[]Rule{rule(cond("pnl", OpAbove, "1"))}, false, "not a figure"},
		"comparison":      {[]Rule{rule(cond(FigureSpread, "=", "1"))}, false, "not a comparison"},
		"net_apr on exit": {[]Rule{rule(cond(FigureNetAPR, OpAbove, "1"))}, true, "net_apr"},
		"all on entry":    {[]Rule{{Conditions: ok[0].Conditions, AllAtOnce: true}}, false, "all at once"},
		"never":           {[]Rule{rule(cond(FigureSpread, OpAbove, "1"), cond(FigureSpread, OpBelow, "1"))}, false, "never hold"},
		"never in units":  {[]Rule{rule(cond(FigureFundingAPR, OpBelow, "10"), cond(FigureFunding8h, OpAbove, "0.01"))}, false, "never hold"},
		"too many":        {[]Rule{ok[0], ok[0], ok[0], ok[0], ok[0], ok[0]}, false, "more than 5"},
	} {
		err := ValidateRules(c.rules, c.exit)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestRulesThatWouldEnterAndExitAtOnceAreRefused(t *testing.T) {
	d := decimal.RequireFromString
	for name, c := range map[string]struct {
		entry, exit []Rule
		stop        string
		refused     bool
	}{
		"the epic's example": {
			entry: []Rule{rule(cond(FigureFundingAPR, OpAbove, "5"), cond(FigureSpread, OpAbove, "1"))},
			exit:  []Rule{rule(cond(FigureSpread, OpBelow, "0")), rule(cond(FigureFundingAPR, OpBelow, "0"))},
			stop:  "3",
		},
		"funding in and out": {
			entry: []Rule{rule(cond(FigureFundingAPR, OpAbove, "20"))},
			exit:  []Rule{rule(cond(FigureFundingAPR, OpBelow, "5"))},
		},
		"spread in and out": {
			entry: []Rule{rule(cond(FigureSpread, OpAbove, "1"))},
			exit:  []Rule{rule(cond(FigureSpread, OpBelow, "0.1"))},
		},
		"funding overlaps": {
			entry:   []Rule{rule(cond(FigureFundingAPR, OpAbove, "5"))},
			exit:    []Rule{rule(cond(FigureFundingAPR, OpAbove, "3"))},
			refused: true,
		},
		"funding overlaps in another unit": {
			entry:   []Rule{rule(cond(FigureNetAPR, OpAbove, "5"))},
			exit:    []Rule{rule(cond(FigureFunding8h, OpBelow, "0.01"))},
			refused: true,
		},
		"spread overlaps": {
			entry:   []Rule{rule(cond(FigureSpread, OpAbove, "1"))},
			exit:    []Rule{rule(cond(FigureSpread, OpBelow, "2"))},
			refused: true,
		},
		"the exit spread is above the entry's, so it cannot be below it": {
			entry: []Rule{rule(cond(FigureSpread, OpAtLeast, "1"))},
			exit:  []Rule{rule(cond(FigureSpread, OpBelow, "1"))},
		},
		"both may be exactly at": {
			entry:   []Rule{rule(cond(FigureSpread, OpAtLeast, "1"))},
			exit:    []Rule{rule(cond(FigureSpread, OpAtMost, "1"))},
			refused: true,
		},
		"another figure is left to the runtime": {
			entry: []Rule{rule(cond(FigureFundingAPR, OpAbove, "20"))},
			exit:  []Rule{rule(cond(FigureSpread, OpBelow, "0"))},
		},
		"one of several entry rules": {
			entry: []Rule{rule(cond(FigureFundingAPR, OpAbove, "20")), rule(cond(FigureFundingAPR, OpAbove, "1"))},
			exit:  []Rule{rule(cond(FigureFundingAPR, OpBelow, "5"))}, refused: true,
		},
		"stop-loss reached at entry": {
			entry: []Rule{rule(cond(FigureSpread, OpAbove, "3"))},
			stop:  "3", refused: true,
		},
	} {
		stop := decimal.Zero
		if c.stop != "" {
			stop = d(c.stop)
		}
		if err := CheckRulesAgainstEachOther(c.entry, c.exit, stop); (err != nil) != c.refused {
			t.Errorf("%s: %v, want refused %v", name, err, c.refused)
		}
	}
}

func TestFundingAndSpreadFigures(t *testing.T) {
	d := decimal.RequireFromString
	// Long pays 0.01 % every 8 h, short receives 0.02 % every 4 h.
	per8h, ok := Funding8hPct(FundingRate{Rate: d("0.0001"), IntervalHours: 8}, FundingRate{Rate: d("0.0002"), IntervalHours: 4})
	if !ok || !per8h.Equal(d("0.03")) {
		t.Fatalf("funding per 8 h = %s %v, want 0.03", per8h, ok)
	}
	if apr := FundingAPRPct(per8h); !apr.Equal(d("32.85")) {
		t.Errorf("apr = %s, want 32.85", apr)
	}
	if _, ok := Funding8hPct(FundingRate{Rate: d("0.0001")}, FundingRate{IntervalHours: 8}); ok {
		t.Error("a rate with no interval was scaled")
	}
	if got := SpreadInOf(d("99"), d("101")); !got.Valid || !got.Decimal.Equal(d("2")) {
		t.Errorf("spread in = %v, want 2", got)
	}
	fees, ok := RoundTripFeesPct(Market{TakerFee: d("0.00055")}, Market{TakerFee: d("0.0005")})
	if !ok || !fees.Equal(d("0.21")) {
		t.Errorf("fees = %s %v, want 0.21", fees, ok)
	}
	if _, ok := RoundTripFeesPct(Market{}, Market{TakerFee: d("0.0005")}); ok {
		t.Error("a market with no fee was taken as free")
	}
}
