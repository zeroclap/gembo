package gembocli

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

// Distance to liquidation, as the API judged it (issue #352).

func away(pct string) *LegRisk {
	return &LegRisk{DistancePct: decimal.NewNullDecimal(decimalOf(pct)), Price: decimal.NewNullDecimal(decimalOf("61000"))}
}

func unjudged(why LegRiskUnknown) *LegRisk { return &LegRisk{Unknown: why} }

func risky(id string, long, short *LegRisk) PositionView {
	p := at(PositionStatusOpen)
	p.ID = id
	return PositionView{Position: p, LongRisk: long, ShortRisk: short}
}

func riskAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, []PositionView{
		risky("pos-far", away("40"), away("55")),
		risky("pos-closed", nil, nil),
		risky("pos-near", away("80"), away("3.25")),
		// One venue states none: the other leg judges it.
		risky("pos-one-stated", unjudged(LegRiskNoLiquidationPrice), away("12")),
		risky("pos-stale", away("90"), unjudged(LegRiskStale)),
		risky("pos-neither", unjudged(LegRiskNoLiquidationPrice), unjudged(LegRiskNoLiquidationPrice)),
	})
	return f
}

func TestListShowsHowFarEachLegIs(t *testing.T) {
	f := riskAPI(t)
	r := f.run("", "positions", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "TO LIQUIDATION LONG/SHORT", "80.0% / 3.3%", "90.0% / unknown (stale)",
		"unknown (none stated) / 12.0%", "- / -")
}

func TestListSortedByRiskPutsWhatIsNotKnownFirst(t *testing.T) {
	f := riskAPI(t)
	want := []string{"pos-neither", "pos-stale", "pos-near", "pos-one-stated", "pos-far", "pos-closed"}

	r := f.run("", "positions", "list", "-sort", "risk")
	wantCode(t, r, 0)
	var got []string
	for _, line := range strings.Split(r.stdout, "\n")[1:] {
		if id, _, ok := strings.Cut(line, " "); ok {
			got = append(got, id)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}

	// -json is what the API sent, in that order.
	r = f.run("", "-json", "positions", "list", "-sort", "risk")
	wantCode(t, r, 0)
	var ps []PositionView
	if err := json.Unmarshal([]byte(r.stdout), &ps); err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, p := range ps {
		got = append(got, p.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("json order %v, want %v", got, want)
	}

	wantCode(t, f.run("", "positions", "list", "-sort", "size"), 2)
}

func TestShowSaysHowFarEachLegIs(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/pos-a", http.StatusOK, risky("pos-a", away("12"), unjudged(LegRiskNeverRead)))
	f.onData("GET /v1/positions/pos-a/orders", http.StatusOK, []ExchangeOrder{})
	r := f.run("", "positions", "show", "pos-a")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "long leg 12.0% of 61000", "short leg unknown (not read)")
}
