package api

// A page of opportunities is not ranked, and gembo reads every page and ranks
// what it read (issue #231). The order it ranks in is the one the API gives the
// list that is not read by pages: these run the built CLI against the real
// handlers and compare the two, with ties and with more rows than a page holds.
// See gembocli_contract_test.go for why the CLI is run as a program.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// listedKeys are the keys of the rows a list reply holds, in order.
func listedKeys(t *testing.T, body []byte) []string {
	t.Helper()
	var resp struct {
		Data []struct {
			Key string `json:"key"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("not a list of opportunities: %v\n%.300s", err, body)
	}
	keys := make([]string, len(resp.Data))
	for i, row := range resp.Data {
		keys[i] = row.Key
	}
	return keys
}

func TestGemboCLIRanksAsTheAPIDoes(t *testing.T) {
	const rows = 1300 // more than two pages of the 500 that gembo asks for
	// A value that repeats, so that most rows tie with others, in an order that
	// is not that of the symbols.
	value := func(i int) string { return fmt.Sprint((i * 7919) % 41) }
	funding := make([]domain.Arbitrage, 0, rows)
	spread := make([]domain.Arbitrage, 0, rows)
	for i := 0; i < rows; i++ {
		symbol := fmt.Sprintf("S%04d/USDT:USDT", (i*37)%rows) // not in the order of the pairs either
		funding = append(funding, contractFundingOpp(symbol, "bybit", "okx", value(i), "1", "0.01", time.Second))
		spread = append(spread, contractSpreadOpp(symbol, "bybit", "okx", "1", value(i), time.Second))
	}
	h := marketDataHandler(&marketDataStore{mockStore: &mockStore{arbitrages: append(funding, spread...)}})
	sizes := &replySizes{Handler: h}
	cli := gembo(t, sizes)

	for _, kind := range []string{"funding", "spread"} {
		t.Run(kind, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newAuthRequest(http.MethodGet, "/v1/arbitrage/"+kind, nil))
			want := listedKeys(t, rec.Body.Bytes())
			if len(want) != rows {
				t.Fatalf("the API lists %d rows, want %d", len(want), rows)
			}

			// -json with no -limit is every row, in the order that gembo ranks.
			out := cli("-json", "opportunities", kind)
			out.want(t, 0)
			var got []struct {
				Key string `json:"key"`
			}
			if err := json.Unmarshal([]byte(out.stdout), &got); err != nil {
				t.Fatalf("not a list: %v\n%.300s", err, out.stdout)
			}
			keys := make([]string, len(got))
			for i, row := range got {
				keys[i] = row.Key
			}
			if !slices.Equal(keys, want) {
				for i := range keys {
					if i >= len(want) || keys[i] != want[i] {
						t.Fatalf("gembo ranks differently from the API at row %d: %s, the API has %s", i+1, keys[i], want[i])
					}
				}
				t.Fatalf("gembo lists %d rows, the API %d", len(keys), len(want))
			}
		})
	}
	if n := sizes.largest(); n > gemboReplyLimit/4 {
		t.Errorf("the largest reply was %d bytes, want pages", n)
	}
}
