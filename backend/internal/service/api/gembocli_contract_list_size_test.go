package api

// The list of funding opportunities is a row for every pair of every venue, and
// grew past the 8 MiB that gembo reads of an ordinary reply (issue #203). These
// run the built CLI against the real handlers with a list over that, as the
// live one was: the commands that read one pair must not depend on its size,
// and the ones that read it whole must still read it. See
// gembocli_contract_test.go for why the CLI is run as a program.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// gemboReplyLimit is what gembo reads of a reply that is not a list of
// opportunities (maxResponseBytes in cli/internal/gembocli/client.go).
const gemboReplyLimit = 8 << 20

// withBulk is arbs followed by the funding opportunities of as many other
// symbols as it takes for the list to be longer than size bytes.
func withBulk(t *testing.T, arbs []domain.Arbitrage, size int) []domain.Arbitrage {
	t.Helper()
	row := func(i int) domain.Arbitrage {
		return contractFundingOpp(fmt.Sprintf("C%05d/USDT:USDT", i), "bybit", "okx", "1", "0.5", "0.01", time.Second)
	}
	one, err := json.Marshal(row(0))
	if err != nil {
		t.Fatal(err)
	}
	out := slices.Clone(arbs)
	for i := 0; i <= size/len(one); i++ {
		out = append(out, row(i))
	}
	return out
}

// replyLength is the size of what a route answers with.
func replyLength(h http.Handler, target string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest(http.MethodGet, target, nil))
	return rec.Body.Len()
}

func TestGemboCLIReadsOpportunitiesWhenTheListIsOverTheReplyLimit(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize = dec("61000"), dec("0.001")
	}
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
	opportunities := withBulk(t, []domain.Arbitrage{funding, spread}, gemboReplyLimit+1<<20)
	// The list is over what gembo reads of any other reply, and what one pair
	// needs is not.
	checkSize := func(t *testing.T, h http.Handler) {
		t.Helper()
		if n := replyLength(h, "/v1/arbitrage/funding"); n <= gemboReplyLimit {
			t.Fatalf("the funding list is %d bytes, want more than %d", n, gemboReplyLimit)
		}
		if n := replyLength(h, "/v1/arbitrage/funding?symbol=BTC%2FUSDT%3AUSDT"); n > 1<<20 {
			t.Fatalf("the funding list of one symbol is %d bytes", n)
		}
	}

	t.Run("the list and a simulation of one pair", func(t *testing.T) {
		st := newSizedStore(sizedBTC, "61000", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
		st.arbitrages = opportunities
		handler := marketDataHandler(&marketDataStore{mockStore: st})
		WithDepthReaders(map[string]base.DepthReader{
			"bybit": &fakeBook{bids: [][2]string{{"60999", "1"}, {"60900", "100"}}, asks: [][2]string{{"61001", "1"}, {"61100", "100"}}},
			"okx":   &fakeBook{bids: [][2]string{{"60999", "100"}, {"60900", "10000"}}, asks: [][2]string{{"61001", "100"}, {"61100", "10000"}}},
		})(handler)
		checkSize(t, handler)
		cli := gembo(t, handler)

		cli("opportunities", "funding", "-short", "-limit", "3").want(t, 0, sizedBTC, "showing 3 of ")
		cli("opportunities", "simulate", "funding", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5").
			want(t, 0, "size         30500: 0.5 base, 500 contracts", "Held for 24h")
		cli("opportunities", "simulate", "spread", "-symbol", sizedBTC, "-buy", "bybit", "-sell", "okx", "-size", "1000", "-target-spread", "0.05").
			want(t, 0, "A what-if: nothing was sent or created.")
	})

	// open is the built CLI against a handler that has the opportunities.
	open := func(t *testing.T) (func(...string) cliRun, *mockPositionStore) {
		t.Helper()
		h, ps := newGuardHandler(&fakeGuardStore{})
		st := h.store.(*mockStore)
		spreadBooks(st, 0) // the spread to close at is 0.50% with these books
		st.arbitrages = opportunities
		h.store = &marketDataStore{mockStore: st} // the API reads by key, as Redis does
		checkSize(t, h)
		return gembo(t, h), ps
	}

	t.Run("an open with a minimum edge", func(t *testing.T) {
		cli, ps := open(t)
		cli(append(slices.Clone(openHalfBTC), "-min-net-apr", "10")...).
			want(t, 0, "edge      net APR after fees 10.74%", "Created position")
		if n := storedPositions(ps); n != 1 {
			t.Fatalf("stored positions = %d, want 1", n)
		}
	})

	t.Run("an open by REF", func(t *testing.T) {
		cli, ps := open(t)
		listed := cli("opportunities", "funding", "-limit", "1")
		listed.want(t, 0, sizedBTC)
		ref := regexp.MustCompile(`REF ([0-9A-Z]{6})\n`).FindStringSubmatch(listed.stdout)
		if ref == nil {
			t.Fatalf("no REF in the list:\n%s", listed.stdout)
		}
		// A REF is a hash, so that finding the row it names reads every row.
		cli("positions", "open", ref[1], "-size", "0.5", "-yes").want(t, 0, "Created position")
		if n := storedPositions(ps); n != 1 {
			t.Fatalf("stored positions = %d, want 1", n)
		}
	})
}
