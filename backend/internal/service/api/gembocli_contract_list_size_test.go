package api

// The list of funding opportunities is a row for every pair of every venue, and
// grew past the 8 MiB that gembo reads of an ordinary reply (issue #203). These
// run the built CLI against the real handlers with a list over that, as the
// live one was: the commands that read one pair must not depend on its size,
// and the ones that read it whole read it a page at a time, so that a list of
// any size can be read, the 64 MiB that gembo once stopped at included (issue
// #231). See gembocli_contract_test.go for why the CLI is run as a program.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// gemboReplyLimit is what gembo reads of a reply (maxResponseBytes in
// cli/internal/gembocli/client.go).
const gemboReplyLimit = 8 << 20

// oldListLimit is what gembo read of a list of opportunities before it read it by
// pages, which was 8 times that of any other reply.
const oldListLimit = 64 << 20

// replySizes is a handler that records how large its replies were.
type replySizes struct {
	http.Handler
	mu      sync.Mutex
	biggest int
}

func (s *replySizes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := httptest.NewRecorder()
	s.Handler.ServeHTTP(rec, r)
	s.mu.Lock()
	s.biggest = max(s.biggest, rec.Body.Len())
	s.mu.Unlock()
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (s *replySizes) largest() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.biggest
}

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

func TestGemboCLIReadsOpportunitiesWhenTheListIsOverTheOldLimit(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize = dec("61000"), dec("0.001")
	}
	spread := contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second)
	opportunities := withBulk(t, []domain.Arbitrage{funding, spread}, oldListLimit+1<<20)
	// The list is over what gembo once read of a list, and so over what it reads
	// of any reply, and what one pair needs is not. It is a page at a time that
	// the commands read, so that no reply they get is anything like either.
	var sizeChecked sync.Once
	checkSize := func(t *testing.T, h http.Handler) {
		t.Helper()
		sizeChecked.Do(func() {
			if n := replyLength(h, "/v1/arbitrage/funding"); n <= oldListLimit {
				t.Fatalf("the funding list is %d bytes, want more than %d", n, oldListLimit)
			}
		})
		if n := replyLength(h, "/v1/arbitrage/funding?symbol=BTC%2FUSDT%3AUSDT"); n > 1<<20 {
			t.Fatalf("the funding list of one symbol is %d bytes", n)
		}
	}
	checkPages := func(t *testing.T, sizes *replySizes) {
		t.Helper()
		if n := sizes.largest(); n == 0 || n > gemboReplyLimit/4 {
			t.Errorf("the largest reply was %d bytes, want pages far under the %d that a reply may hold", n, gemboReplyLimit)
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
		sizes := &replySizes{Handler: handler}
		cli := gembo(t, sizes)

		cli("opportunities", "funding", "-short", "-limit", "3").want(t, 0, sizedBTC, "showing 3 of ")
		cli("opportunities", "spread", "-short", "-limit", "3").want(t, 0, sizedBTC)
		checkPages(t, sizes)
		cli("opportunities", "simulate", "funding", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5").
			want(t, 0, "size         30500: 0.5 base, 500 contracts", "Held for 24h")
		cli("opportunities", "simulate", "spread", "-symbol", sizedBTC, "-buy", "bybit", "-sell", "okx", "-size", "1000", "-target-spread", "0.05").
			want(t, 0, "A what-if: nothing was sent or created.")
	})

	// open is the built CLI against a handler that has the opportunities.
	open := func(t *testing.T) (func(...string) cliRun, *mockPositionStore, *replySizes) {
		t.Helper()
		h, ps := newGuardHandler(&fakeGuardStore{})
		st := h.store.(*mockStore)
		spreadBooks(st, 0) // the spread to close at is 0.50% with these books
		st.arbitrages = opportunities
		h.store = &marketDataStore{mockStore: st} // the API reads by key, as Redis does
		checkSize(t, h)
		sizes := &replySizes{Handler: h}
		return gembo(t, sizes), ps, sizes
	}

	t.Run("an open with a minimum edge", func(t *testing.T) {
		cli, ps, _ := open(t)
		cli(append(slices.Clone(openHalfBTC), "-min-net-apr", "10")...).
			want(t, 0, "edge      net APR after fees 10.74%", "Created position")
		if n := storedPositions(ps); n != 1 {
			t.Fatalf("stored positions = %d, want 1", n)
		}
	})

	t.Run("an open by REF", func(t *testing.T) {
		cli, ps, sizes := open(t)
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
		checkPages(t, sizes)
	})
}
