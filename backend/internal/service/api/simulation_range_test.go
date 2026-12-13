package api

// What a funding simulation says the pair paid over the last 24 hours, from the
// stored funding history (issue #170).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// storedPairs is a funding history store by exchange, all of sizedBTC.
type storedPairs struct {
	stored map[string]domain.ContractFundingHistory
	err    error
}

func (s storedPairs) FundingHistories(_ context.Context, exchange string, _ []string) (map[string]domain.ContractFundingHistory, error) {
	h, ok := s.stored[exchange]
	if !ok {
		return nil, s.err
	}
	return map[string]domain.ContractFundingHistory{sizedBTC: h}, s.err
}

// paidEvery8h is a contract read just now that paid rate every 8 hours for the
// whole stored span.
func paidEvery8h(rate string) domain.ContractFundingHistory {
	now := time.Now().UTC()
	h := domain.ContractFundingHistory{Coverage: domain.FundingCoverage{From: now.Add(-184 * time.Hour), Through: now}}
	for at := h.Coverage.From.Truncate(8 * time.Hour).Add(8 * time.Hour); !at.After(now); at = at.Add(8 * time.Hour) {
		h.Settlements = append(h.Settlements, domain.FundingSettlement{SettledAt: at, Rate: dec(rate)})
	}
	return h
}

func TestSimulatedFundingRangeIsWhatThePairPaid(t *testing.T) {
	funding := contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)
	next := time.Now().UTC().Truncate(8 * time.Hour).Add(8 * time.Hour)
	for _, leg := range []*domain.ArbitrageLeg{&funding.Funding.Long, &funding.Funding.Short} {
		leg.Price, leg.ContractSize, leg.NextFundingAt = dec("61000"), dec("0.001"), next
	}
	body := `{"symbol":"` + sizedBTC + `","long_exchange_id":"bybit","short_exchange_id":"okx",
		"size_type":"quantity","quantity":"0.5","slippage_pct":"0"}`

	simulate := func(t *testing.T, history FundingHistoryReader) *httptest.ResponseRecorder {
		t.Helper()
		h := marketDataHandler(&marketDataStore{mockStore: &mockStore{arbitrages: []domain.Arbitrage{funding}}})
		if history != nil {
			WithFundingHistory(history)(h)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newAuthRequest("POST", "/v1/arbitrage/funding/simulate", strings.NewReader(body)))
		return rec
	}
	type served struct {
		Min     *string                 `json:"min_rate_8h"`
		Max     *string                 `json:"max_rate_8h"`
		Mean    *string                 `json:"mean_rate_8h"`
		Current string                  `json:"current_rate_8h"`
		Missing []domain.FundingMissing `json:"missing"`
	}
	rangeOf := func(t *testing.T, rec *httptest.ResponseRecorder) served {
		t.Helper()
		var reply struct {
			Data struct {
				Range served `json:"funding_range_24h"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status %d: %v: %s", rec.Code, err, rec.Body.String())
		}
		return reply.Data.Range
	}
	text := func(s *string) string {
		if s == nil {
			return "null"
		}
		return *s
	}

	t.Run("with both legs' history", func(t *testing.T) {
		got := rangeOf(t, simulate(t, storedPairs{stored: map[string]domain.ContractFundingHistory{
			"bybit": paidEvery8h("0.0001"), "okx": paidEvery8h("0.0003"),
		}}))
		if text(got.Min) != "0.0002" || text(got.Max) != "0.0002" || text(got.Mean) != "0.0002" || got.Current != "0.0001" {
			t.Errorf("range = %s, %s, %s, current %s", text(got.Min), text(got.Max), text(got.Mean), got.Current)
		}
		if got.Missing == nil || len(got.Missing) != 0 {
			t.Errorf("missing = %+v, want an empty list", got.Missing)
		}
	})

	for name, history := range map[string]FundingHistoryReader{
		"with one leg never read": storedPairs{stored: map[string]domain.ContractFundingHistory{"bybit": paidEvery8h("0.0001")}},
		"with no history at all":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			got := rangeOf(t, simulate(t, history))
			if got.Min != nil || got.Max != nil || got.Mean != nil || got.Current != "0.0001" {
				t.Errorf("range = %s, %s, %s, current %s", text(got.Min), text(got.Max), text(got.Mean), got.Current)
			}
			last := domain.FundingMissing{ExchangeID: "okx", Side: domain.PositionSideShort, Reason: domain.FundingNotYetBackfilled}
			if len(got.Missing) == 0 || got.Missing[len(got.Missing)-1] != last {
				t.Errorf("missing = %+v", got.Missing)
			}
		})
	}

	t.Run("when the history cannot be read", func(t *testing.T) {
		rec := simulate(t, storedPairs{err: errors.New("redis is gone")})
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("status %d, want 500: %s", rec.Code, rec.Body.String())
		}
	})
}
