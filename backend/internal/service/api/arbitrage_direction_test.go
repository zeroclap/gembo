package api

// The store keeps one opportunity for two exchanges, in one direction, and finds
// it by the pair either way round. Whoever means a direction must not be given
// the opposite trade (issue #139).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestSimulateTheOppositeTradeIsNotFound(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize = dec("61000"), dec("0.001")
	}
	h := marketDataHandler(&marketDataStore{mockStore: &mockStore{arbitrages: []domain.Arbitrage{
		funding, contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second),
	}}})

	fundingBody := func(long, short string) string {
		return `{"symbol":"` + sizedBTC + `","long_exchange_id":"` + long + `","short_exchange_id":"` + short + `",
			"size_type":"quantity","quantity":"0.5","slippage_pct":"0"}`
	}
	spreadBody := func(buy, sell string) string {
		return `{"symbol":"` + sizedBTC + `","buy_exchange_id":"` + buy + `","sell_exchange_id":"` + sell + `",
			"position_size":"1000","target_spread_pct":"0.05","slippage_pct":"0"}`
	}
	for name, tc := range map[string]struct {
		path, body string
		found      bool
	}{
		"funding":               {"/v1/arbitrage/funding/simulate", fundingBody("bybit", "okx"), true},
		"funding the other way": {"/v1/arbitrage/funding/simulate", fundingBody("okx", "bybit"), false},
		"spread":                {"/v1/arbitrage/spread/simulate", spreadBody("bybit", "okx"), true},
		"spread the other way":  {"/v1/arbitrage/spread/simulate", spreadBody("okx", "bybit"), false},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newAuthRequest("POST", tc.path, strings.NewReader(tc.body)))
			if tc.found {
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body.String())
				}
				return
			}
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status %d, want 404: %s", rec.Code, rec.Body.String())
			}
			if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "not_found" {
				t.Errorf("error %+v, want not_found", resp.Error)
			}
		})
	}
}

// The position is long bybit, short okx: it buys on bybit and sells on okx.
func TestSpreadPositionSnapshotsOnlyItsOwnDirection(t *testing.T) {
	for name, tc := range map[string]struct {
		buy, sell string
		kept      bool
	}{
		"the same trade":     {"bybit", "okx", true},
		"the opposite trade": {"okx", "bybit", false},
	} {
		t.Run(name, func(t *testing.T) {
			ps := newMockPositionStore()
			st := newSizedStore(sizedBTC, "60000",
				bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
			spreadBooks(st, 0)
			st.arbitrages = []domain.Arbitrage{contractSpreadOpp(sizedBTC, tc.buy, tc.sell, "0.31", "0.1", time.Second)}
			h := newTestHandler(ps, st)
			h.store = &marketDataStore{mockStore: st}

			body := `{"symbol":"` + sizedBTC + `",
				"long_exchange_id":"bybit","long_credential_id":"cred-long",
				"short_exchange_id":"okx","short_credential_id":"cred-short",
				"size_type":"quantity","requested_size":"0.01",
				"target_spread_pct":"0.10","stop_loss_spread_pct":"1.00"}`
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newAuthRequest("POST", "/v1/positions", strings.NewReader(body)))
			if rec.Code != http.StatusCreated || len(ps.positions) != 1 {
				t.Fatalf("status %d, %d positions: %s", rec.Code, len(ps.positions), rec.Body.String())
			}
			for _, p := range ps.positions {
				if !tc.kept {
					if string(p.Snapshot) != `{"absent":"gone"}` {
						t.Errorf("snapshot = %s, want the opportunity to be marked gone", p.Snapshot)
					}
					continue
				}
				var got domain.Arbitrage
				if err := json.Unmarshal(p.Snapshot, &got); err != nil || got.Spread == nil || got.Spread.BuyExchangeID != "bybit" {
					t.Errorf("snapshot = %s (%v), want the opportunity to buy on bybit", p.Snapshot, err)
				}
			}
		})
	}
}
