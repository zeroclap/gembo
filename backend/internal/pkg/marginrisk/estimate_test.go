package marginrisk

import (
	"errors"
	"testing"
)

// Two base units entered at 100 with 40 of margin and a maintenance rate of 1%:
// the long leg is liquidated at (200-40)/(2*0.99), the short at (40+200)/(2*1.01).
var (
	longLeg  = Leg{Side: "long", LiquidationPrice: d("80.808080808080808"), MarkPrice: d("100")}
	shortLeg = Leg{Side: "short", LiquidationPrice: d("118.8118811881188119"), MarkPrice: d("100")}
	held     = Held{BaseQty: d("2"), Collateral: d("40"), MaintenanceMargin: d("2"), Notional: d("200")}
)

func TestMaintenanceRate(t *testing.T) {
	unstated := held
	unstated.MaintenanceMargin = d("0")
	for name, leg := range map[string]Leg{"long": longLeg, "short": shortLeg} {
		for how, h := range map[string]Held{"stated": held, "from the liquidation price": unstated} {
			got, err := MaintenanceRate(leg, h)
			if err != nil || !got.Round(6).Equal(d("0.01")) {
				t.Errorf("%s, %s: %s, %v", name, how, got, err)
			}
		}
	}
	wrong := held
	wrong.MaintenanceMargin = d("150")
	if _, err := MaintenanceRate(longLeg, wrong); err == nil {
		t.Error("a rate of 75% was taken")
	}
	if _, err := MaintenanceRate(longLeg, Held{BaseQty: d("2")}); err == nil {
		t.Error("a rate was made from nothing")
	}
}

func TestNeededAndAfter(t *testing.T) {
	for name, tc := range map[string]struct {
		leg          Leg
		to, amount   string
		liquidatesAt string
	}{
		// From 19.19% to 30%: the price of liquidation goes to 70, or to 130.
		"long":  {longLeg, "30", "21.4", "70"},
		"short": {shortLeg, "30", "22.6", "130"},
	} {
		amount, err := Needed(tc.leg, held, d(tc.to))
		if err != nil || !amount.Equal(d(tc.amount)) {
			t.Errorf("%s: needed %s, %v, want %s", name, amount, err, tc.amount)
			continue
		}
		after, err := After(tc.leg, held, amount)
		if err != nil || !after.Round(2).Equal(d(tc.liquidatesAt)) {
			t.Errorf("%s: after %s, %v, want %s", name, after, err, tc.liquidatesAt)
		}
	}
	for name, leg := range map[string]Leg{"long": longLeg, "short": shortLeg} {
		if _, err := Needed(leg, held, d("10")); !errors.Is(err, ErrAlreadyThere) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The nearer of the mark and the quote is what the distance is measured from.
	quoted := longLeg
	quoted.Quote = d("90")
	if amount, err := Needed(quoted, held, d("30")); err != nil || !amount.Equal(d("35.26")) {
		t.Errorf("from the quote: %s, %v", amount, err)
	}
	if after, err := After(longLeg, held, d("1000")); err != nil || !after.IsZero() {
		t.Errorf("more margin than the position is worth: %s, %v", after, err)
	}
}
