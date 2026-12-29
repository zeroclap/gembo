package marginrisk

import (
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestJudge(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	fresh, old := now.Add(-15*time.Second), now.Add(-MaxFiguresAge-time.Second)
	long := Leg{Side: "long", LiquidationPrice: d("60"), MarkPrice: d("100"), ReadAt: &fresh}
	short := Leg{Side: "short", LiquidationPrice: d("140"), MarkPrice: d("100"), ReadAt: &fresh}
	with := func(l Leg, change func(*Leg)) Leg { change(&l); return l }

	for name, tc := range map[string]struct {
		leg             Leg
		distance, price string
		unknown         domain.LegRiskUnknown
	}{
		"long by the mark":  {leg: long, distance: "40", price: "100"},
		"short by the mark": {leg: short, distance: "40", price: "100"},
		// The worse of the two prices.
		"long, lower quote":   {leg: with(long, func(l *Leg) { l.Quote = d("80") }), distance: "25", price: "80"},
		"long, higher quote":  {leg: with(long, func(l *Leg) { l.Quote = d("120") }), distance: "40", price: "100"},
		"short, higher quote": {leg: with(short, func(l *Leg) { l.Quote = d("112") }), distance: "25", price: "112"},
		"short, lower quote":  {leg: with(short, func(l *Leg) { l.Quote = d("90") }), distance: "40", price: "100"},
		"quote alone":         {leg: with(long, func(l *Leg) { l.MarkPrice, l.Quote = d("0"), d("75") }), distance: "20", price: "75"},
		"past it":             {leg: with(long, func(l *Leg) { l.Quote = d("50") }), distance: "-20", price: "50"},
		// What is not known is not safe.
		"never read": {leg: with(long, func(l *Leg) { l.ReadAt = nil }), price: "100", unknown: domain.LegRiskNeverRead},
		"stale":      {leg: with(long, func(l *Leg) { l.ReadAt = &old }), price: "100", unknown: domain.LegRiskStale},
		"none stated": {leg: with(long, func(l *Leg) { l.LiquidationPrice = d("0") }), price: "100",
			unknown: domain.LegRiskNoLiquidationPrice},
		"no price": {leg: with(long, func(l *Leg) { l.MarkPrice = d("0") }), unknown: domain.LegRiskNoPrice},
	} {
		got := Judge(tc.leg, now)
		distance, price := "", ""
		if got.DistancePct.Valid {
			distance = got.DistancePct.Decimal.String()
		}
		if got.Price.Valid {
			price = got.Price.Decimal.String()
		}
		if distance != tc.distance || price != tc.price || got.Unknown != tc.unknown {
			t.Errorf("%s: distance %q price %q unknown %q, want %q %q %q",
				name, distance, price, got.Unknown, tc.distance, tc.price, tc.unknown)
		}
	}
}
