package api

// The built gembo against the real routes, for the max impact of an open
// (issue #177): what it sends, what a refusal says, and what it then shows.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// impactBooks are books around 61000, 1 BTC at the best prices and 100 behind:
// 0.0016 % of impact for up to 1 BTC, and 0.083 % for 2.
func impactBooks() (bybit, okx *fakeBook) {
	bybit = &fakeBook{bids: [][2]string{{"60999", "1"}, {"60900", "100"}}, asks: [][2]string{{"61001", "1"}, {"61100", "100"}}}
	okx = &fakeBook{bids: [][2]string{{"60999", "100"}, {"60900", "10000"}}, asks: [][2]string{{"61001", "100"}, {"61100", "10000"}}}
	return bybit, okx
}

func TestGemboCLIOpenWithAMaxImpact(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	bybit, okx := impactBooks()
	WithDepthReaders(map[string]base.DepthReader{"bybit": bybit, "okx": okx})(h)
	cli := gembo(t, h)
	open := func(more ...string) cliRun {
		return cli(append([]string{"positions", "open", "-yes", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx"}, more...)...)
	}

	// The preflight says no, and nothing is asked to be created.
	open("-size", "2", "-max-impact", "0.05").want(t, 1,
		"[depth_limit] bybit long leg: at 2 the impact going in is 0.08", "[depth_limit] okx short leg",
		"over the limit of 0.05%", "can open  no", "nothing was created")
	open("-size", "2", "-slippage", "0.05").want(t, 1, "[depth_limit]", "can open  no")
	if n := storedPositions(ps); n != 0 {
		t.Fatalf("%d positions stored after a refusal", n)
	}

	// The same size in portions that fit.
	open("-size", "2", "-portion", "1", "-max-impact", "0.05").want(t, 0, "can open  yes", "Created position")
	p := ps.positions["pos-"+sizedBTC]
	if p == nil || !p.MaxImpactPct.Equal(dec("0.05")) {
		t.Fatalf("stored position = %+v, want the max impact", p)
	}
	p.LongExitImpactPct = decimal.NewNullDecimal(dec("0.012"))
	cli("positions", "show", p.ID).want(t, 0,
		"max impact  0.05% on each open order; closing, as the books showed at the open: long 0.012%, short unknown")
}

// The books can change between the preflight and the create: the route's own
// refusal then reaches the operator.
func TestGemboCLIShowsWhyTheCreateRouteRefusesForDepth(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	bybit, okx := impactBooks()
	WithDepthReaders(map[string]base.DepthReader{"bybit": bybit, "okx": okx})(h)
	cli := gembo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/deals" {
			okx.mu.Lock()
			okx.asks = [][2]string{{"61100", "10000"}}
			okx.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))

	cli(append(openHalfBTC, "-max-impact", "0.05")...).want(t, 1, "can open  yes", "depth_limit (HTTP 400)",
		"no position was created", "okx short leg", "the impact going in")
	if n := storedPositions(ps); n != 0 {
		t.Fatalf("%d positions stored", n)
	}
}

// pnl show prints what the books predicted beside what was filled, from the
// report the route computes.
func TestGemboCLIShowsThePredictedFills(t *testing.T) {
	h, ps, _ := pnlHandler(t)
	predict := func(quoted, predicted decimal.NullDecimal) {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		for i, o := range ps.orders["pos-1"] {
			if o.Action == "open" {
				ps.orders["pos-1"][i].QuotedPrice, ps.orders["pos-1"][i].PredictedPrice = quoted, predicted
			}
		}
	}

	predict(decimal.NewNullDecimal(dec("99")), decimal.NewNullDecimal(dec("99.5")))
	gembo(t, h)("pnl", "show", "pos-1").want(t, 0, "Books at each open order, against what it filled:",
		"long  quoted 99, predicted 99.5, filled 100", "short quoted 99, predicted 99.5, filled 102")

	// A position opened without a limit has no such part.
	predict(decimal.NullDecimal{}, decimal.NullDecimal{})
	if got := gembo(t, h)("pnl", "show", "pos-1"); got.code != 0 || strings.Contains(got.stdout, "Books at each open order") {
		t.Errorf("status %d:\n%s", got.code, got.stdout)
	}
}
