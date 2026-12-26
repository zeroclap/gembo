package htx

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// censusValues is the most values a field may take to be listed: one that tells a
// kind of contract from another takes a few.
const censusValues = 12

// fieldCensus lists every field of the raw contract list that takes a few values,
// with how many USDT perpetuals carry each, counted apart for those whose asset
// class is known and those whose is not. A field whose values part the two is the
// one ccxtutil.AssetClassOf needs (issue #244), or the marker of a pre-market
// contract.
func fieldCensus(raw []ccxt.MarketInterface) []string {
	counts := map[string]map[string]*[2]int{}
	for _, m := range raw {
		info, ok := m.Info.(map[string]any)
		if !ok || !hasFunding(m) {
			continue
		}
		group := 0
		if ccxtutil.AssetClassOf(exchangeID, m) == domain.AssetClassUnknown {
			group = 1
		}
		for key, v := range info {
			value := fmt.Sprintf("%q", text(v))
			if counts[key] == nil {
				counts[key] = map[string]*[2]int{}
			}
			if counts[key][value] == nil {
				counts[key][value] = &[2]int{}
			}
			counts[key][value][group]++
		}
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(counts)) {
		if len(counts[key]) > censusValues {
			continue
		}
		var parts []string
		for _, value := range slices.Sorted(maps.Keys(counts[key])) {
			n := counts[key][value]
			parts = append(parts, fmt.Sprintf("%s: %d classed, %d not", value, n[0], n[1]))
		}
		out = append(out, key+" = "+strings.Join(parts, "; "))
	}
	return out
}

func TestFieldCensusPartsTheClassedFromTheRest(t *testing.T) {
	yes := true
	var raw []ccxt.MarketInterface
	for i := range 40 {
		created, zone := "20201021", ""
		if i >= 30 {
			created, zone = "20260210", "stock"
		}
		raw = append(raw, ccxt.MarketInterface{
			Active: &yes, Swap: &yes, Linear: &yes, Settle: new("USDT"),
			Info: map[string]any{"contract_code": fmt.Sprintf("C%d-USDT", i), "create_date": created, "zone": zone, "status": int64(1)},
		})
	}
	got := fieldCensus(raw)
	want := []string{
		`create_date = "20201021": 30 classed, 0 not; "20260210": 0 classed, 10 not`,
		`status = "1": 30 classed, 10 not`,
		`zone = "": 30 classed, 0 not; "stock": 0 classed, 10 not`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
