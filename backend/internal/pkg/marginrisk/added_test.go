package marginrisk

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func d(v string) decimal.Decimal { return decimal.RequireFromString(v) }

// figures is a read of 2 contracts of size 0.5: one base unit.
func figures(collateral, pnl, liquidation string) domain.MarginFigures {
	return domain.MarginFigures{
		Contracts: d("2"), Collateral: d(collateral), UnrealizedPnL: d(pnl), LiquidationPrice: d(liquidation),
	}
}

func TestAdded(t *testing.T) {
	changed := figures("110", "0", "60")
	changed.Contracts = d("3")
	for name, tc := range map[string]struct {
		leg           string
		before, after domain.MarginFigures
		want          bool
	}{
		"nothing moved":            {"long", figures("100", "0", "70"), figures("100", "0", "70"), false},
		"collateral up":            {"long", figures("100", "0", "0"), figures("110", "0", "0"), true},
		"collateral up too little": {"long", figures("100", "0", "0"), figures("104", "0", "0"), false},
		"half is enough":           {"long", figures("100", "0", "0"), figures("105", "0", "0"), true},
		// Where the collateral counts P&L, a rising price is not a transfer.
		"P&L in the collateral": {"long", figures("100", "0", "0"), figures("110", "10", "0"), false},
		// Where it does not, a falling P&L is not one either.
		"P&L beside the collateral":    {"long", figures("100", "0", "0"), figures("100", "-10", "0"), false},
		"long liquidation moved down":  {"long", figures("100", "0", "70"), figures("100", "0", "65"), true},
		"long liquidation moved up":    {"long", figures("100", "0", "70"), figures("100", "0", "80"), false},
		"short liquidation moved up":   {"short", figures("100", "0", "130"), figures("100", "0", "135"), true},
		"short liquidation moved down": {"short", figures("100", "0", "130"), figures("100", "0", "120"), false},
		"long liquidation gone":        {"long", figures("100", "0", "70"), figures("103", "0", "0"), true},
		"long gone, margin not up":     {"long", figures("100", "0", "70"), figures("100", "0", "0"), false},
		"short liquidation gone":       {"short", figures("100", "0", "130"), figures("103", "0", "0"), false},
		"size changed":                 {"long", figures("100", "0", "70"), changed, false},
		"no position after":            {"long", figures("100", "0", "70"), domain.MarginFigures{}, false},
	} {
		if got := Added(tc.before, tc.after, tc.leg, d("0.5"), d("10")); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
