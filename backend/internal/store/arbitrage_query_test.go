package store

import (
	"slices"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestArbitrageMemberNamesThePairWhicheverWayRound(t *testing.T) {
	got := ArbitrageMember(domain.ArbitrageTypeFunding, "BTC/USDT:USDT", "okx", "bybit")
	if want := "BTC/USDT:USDT|funding|bybit|okx"; got != want {
		t.Errorf("member = %q, want %q", got, want)
	}
	if other := ArbitrageMember(domain.ArbitrageTypeFunding, "BTC/USDT:USDT", "bybit", "okx"); other != got {
		t.Errorf("the other way round = %q, want %q", other, got)
	}
}

func TestPickChoosesTheMembersOfAQueryInOrder(t *testing.T) {
	members := []string{
		"ETH/USDT:USDT|funding|bybit|okx",
		"BTC/USDT:USDT|spread|bybit|okx",
		"BTC/USDT:USDT|funding|gate|okx",
		"WBTC/USDT:USDT|funding|bybit|okx",
		"BTC/USDT:USDT|funding|bybit|okx",
		"not a member",
		"BTC/USDT:USDT|funding|bybit", // an exchange short
		"BTC/USDT:USDT|funding",
		"",
	}
	funding := []string{
		"BTC/USDT:USDT|funding|bybit|okx",
		"BTC/USDT:USDT|funding|gate|okx",
		"ETH/USDT:USDT|funding|bybit|okx",
		"WBTC/USDT:USDT|funding|bybit|okx",
	}
	for name, tc := range map[string]struct {
		q        ArbitrageQuery
		want     []string
		wantNext string
	}{
		"every row of a strategy, in order": {ArbitrageQuery{Type: domain.ArbitrageTypeFunding}, funding, ""},
		"the other strategy":                {ArbitrageQuery{Type: domain.ArbitrageTypeSpread}, []string{"BTC/USDT:USDT|spread|bybit|okx"}, ""},
		"no strategy":                       {ArbitrageQuery{}, nil, ""},
		"a symbol": {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT"},
			[]string{"BTC/USDT:USDT|funding|bybit|okx", "BTC/USDT:USDT|funding|gate|okx"}, ""},
		"a symbol that is the end of another": {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Symbol: "BTC"}, nil, ""},
		"a first page":                        {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 3}, funding[:3], funding[2]},
		"the page after it":                   {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 3, After: funding[2]}, funding[3:], ""},
		"a page that ends at the last":        {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 4}, funding, ""},
		"after a pair that is not stored":     {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, After: "C"}, funding[2:], ""},
		"after the last":                      {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, After: funding[3]}, nil, ""},
		"a symbol's page": {ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT", Limit: 1},
			funding[:1], funding[0]},
	} {
		t.Run(name, func(t *testing.T) {
			before := slices.Clone(members)
			got, next := tc.q.Pick(members)
			if !slices.Equal(got, tc.want) || next != tc.wantNext {
				t.Errorf("Pick = %v, next %q, want %v, next %q", got, next, tc.want, tc.wantNext)
			}
			if !slices.Equal(members, before) {
				t.Errorf("Pick changed the members it was given: %v", members)
			}
		})
	}
}

// Pages that follow one another hold every member once, however many go in a
// page and wherever the pairs are in what the store listed.
func TestPickPagesCoverEveryMemberOnce(t *testing.T) {
	var members []string
	for _, symbol := range []string{"Z/USDT:USDT", "A/USDT:USDT", "M/USDT:USDT", "1000X/USDT:USDT"} {
		for _, ex := range [][2]string{{"bybit", "okx"}, {"binance", "gate"}, {"gate", "okx"}} {
			members = append(members, ArbitrageMember(domain.ArbitrageTypeFunding, symbol, ex[0], ex[1]))
		}
	}
	want := slices.Clone(members)
	slices.Sort(want)
	for limit := 1; limit <= len(members)+1; limit++ {
		var got []string
		q := ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: limit}
		for pages := 0; ; pages++ {
			if pages > len(members) {
				t.Fatalf("limit %d: no last page", limit)
			}
			picked, next := q.Pick(members)
			got = append(got, picked...)
			if next == "" {
				break
			}
			q.After = next
		}
		if !slices.Equal(got, want) {
			t.Fatalf("limit %d: pages hold %v, want %v", limit, got, want)
		}
	}
}
