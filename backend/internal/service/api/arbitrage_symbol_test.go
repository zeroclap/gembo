package api

// The lists of opportunities take the symbol of the opportunity a client is
// looking for (issue #203). The list of every pair of every venue is the
// largest reply the API gives, and a client that wants one pair must not have
// to read it.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestListOpportunitiesOfOneSymbol(t *testing.T) {
	const (
		btc  = "BTC/USDT:USDT"
		eth  = "ETH/USDT:USDT"
		wbtc = "WBTC/USDT:USDT"
	)
	st := &mockStore{arbitrages: []domain.Arbitrage{
		contractFundingOpp(btc, "bybit", "okx", "10", "9", "0.01", time.Second),
		contractFundingOpp(btc, "gate", "okx", "30", "29", "0.01", time.Second),
		contractFundingOpp(eth, "bybit", "okx", "20", "19", "0.01", time.Second),
		contractFundingOpp(wbtc, "bybit", "okx", "40", "39", "0.01", time.Second),
		contractSpreadOpp(btc, "bybit", "okx", "0.3", "0.1", time.Second),
		contractSpreadOpp(btc, "gate", "okx", "0.5", "0.3", time.Second),
		contractSpreadOpp(eth, "bybit", "okx", "0.4", "0.2", time.Second),
	}}
	h := newTestHandler(newMockPositionStore(), st)

	for name, tc := range map[string]struct {
		target string
		want   []string // the keys of the rows, in the order served
	}{
		"every funding opportunity, highest APR first": {
			"/v1/arbitrage/funding",
			[]string{"funding|WBTC/USDT:USDT|bybit|okx", "funding|BTC/USDT:USDT|gate|okx", "funding|ETH/USDT:USDT|bybit|okx", "funding|BTC/USDT:USDT|bybit|okx"},
		},
		"the funding opportunities of a symbol": {
			"/v1/arbitrage/funding?symbol=BTC%2FUSDT%3AUSDT",
			[]string{"funding|BTC/USDT:USDT|gate|okx", "funding|BTC/USDT:USDT|bybit|okx"},
		},
		"every spread opportunity, highest net spread first": {
			"/v1/arbitrage/spread",
			[]string{"spread|BTC/USDT:USDT|gate|okx", "spread|ETH/USDT:USDT|bybit|okx", "spread|BTC/USDT:USDT|bybit|okx"},
		},
		"the spread opportunities of a symbol": {
			"/v1/arbitrage/spread?symbol=BTC%2FUSDT%3AUSDT",
			[]string{"spread|BTC/USDT:USDT|gate|okx", "spread|BTC/USDT:USDT|bybit|okx"},
		},
		"a symbol with none": {"/v1/arbitrage/funding?symbol=DOGE%2FUSDT%3AUSDT", []string{}},
		// The symbol is spelled as the replies spell it: a base coin or another
		// case is not it, and a name that ends in the same coin is another symbol.
		"a base coin":                     {"/v1/arbitrage/funding?symbol=BTC", []string{}},
		"another case":                    {"/v1/arbitrage/spread?symbol=btc%2Fusdt%3Ausdt", []string{}},
		"a longer name with the same end": {"/v1/arbitrage/funding?symbol=" + wbtc, []string{"funding|WBTC/USDT:USDT|bybit|okx"}},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newAuthRequest(http.MethodGet, tc.target, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Data *[]struct {
					Key string `json:"key"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Data == nil {
				t.Fatalf("data is null, want a list: %s", rec.Body.String())
			}
			got := []string{}
			for _, row := range *body.Data {
				got = append(got, row.Key)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
		})
	}
}

// A symbol that is named and empty is a mistake, not a request for every one.
func TestListOpportunitiesRefusesAnEmptySymbol(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), &mockStore{arbitrages: []domain.Arbitrage{
		contractFundingOpp("BTC/USDT:USDT", "bybit", "okx", "10", "9", "0.01", time.Second),
	}})
	for _, route := range []string{"/v1/arbitrage/funding", "/v1/arbitrage/spread"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newAuthRequest(http.MethodGet, route+"?symbol=", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400: %s", route, rec.Code, rec.Body.String())
		}
		if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "bad_request" {
			t.Errorf("%s: error %+v, want bad_request", route, resp.Error)
		}
	}
}
