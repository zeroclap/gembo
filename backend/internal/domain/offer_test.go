package domain

import (
	"encoding/json"
	"testing"
)

func TestAbsentOfferIsReadBack(t *testing.T) {
	for _, why := range []OfferAbsence{OfferGone, OfferLookupFailed} {
		raw := AbsentOffer(why)
		if want := `{"absent":"` + string(why) + `"}`; string(raw) != want {
			t.Errorf("AbsentOffer(%q) = %s, want %s", why, raw, want)
		}
		if got := OfferAbsenceOf(raw); got != why {
			t.Errorf("OfferAbsenceOf(%s) = %q, want %q", raw, got, why)
		}
	}
}

func TestOfferAbsenceOfSaysNothingWhenTheSnapshotDoesNot(t *testing.T) {
	opportunity, err := json.Marshal(Arbitrage{Type: ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT"})
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]json.RawMessage{
		"nothing":       nil,
		"empty":         json.RawMessage(`{}`),
		"an offer":      opportunity,
		"not an object": json.RawMessage(`"gone"`),
		"not JSON":      json.RawMessage(`gone`),
	} {
		if got := OfferAbsenceOf(raw); got != "" {
			t.Errorf("%s: OfferAbsenceOf(%s) = %q, want none", name, raw, got)
		}
	}
}
