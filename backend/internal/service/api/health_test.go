package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// historyExchange is a venue whose funding history is read.
type historyExchange struct{ mockExchange }

func (historyExchange) FundingSettlements(context.Context, string, time.Time, time.Time) ([]domain.FundingSettlement, error) {
	return nil, nil
}

// historyStatuses is what the collector reported, by venue.
type historyStatuses struct {
	byVenue map[string]domain.FundingHistoryStatus
	err     error
}

func (h historyStatuses) FundingHistoryStatus(_ context.Context, id string) (*domain.FundingHistoryStatus, error) {
	if s, ok := h.byVenue[id]; ok {
		return &s, h.err
	}
	return nil, h.err
}

// historyRegistry holds two venues whose history is read and one, htx, whose is not.
func historyRegistry() *base.Registry {
	registry := base.NewRegistry()
	registry.Register(&historyExchange{mockExchange{id: "okx"}})
	registry.Register(&historyExchange{mockExchange{id: "bybit"}})
	registry.Register(&mockExchange{id: "htx"})
	return registry
}

func health(t *testing.T, h *Handler) healthView {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var reply struct {
		Data healthView `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.Data
}

func TestHealthReportsTheFundingHistoryOfEachVenueThatHasOne(t *testing.T) {
	settled := time.Now().Add(-90 * time.Second).UTC().Truncate(time.Second)
	bybit := domain.FundingHistoryStatus{
		ExchangeID: "bybit", Tracked: 5, Complete: 3, Pending: 1, Errors: 1,
		NewestSettlementAt: settled, UpdatedAt: settled.Add(time.Second),
	}
	h := NewHandler(historyRegistry(), &mockStore{},
		WithFundingHistoryStatus(historyStatuses{byVenue: map[string]domain.FundingHistoryStatus{"bybit": bybit}}))

	got := health(t, h)
	if got.Status != "ok" || got.FundingHistoryError != "" || len(got.FundingHistory) != 2 {
		t.Fatalf("health = %+v", got)
	}
	first, second := got.FundingHistory[0], got.FundingHistory[1]
	if first.FundingHistoryStatus != bybit || !first.Reported {
		t.Errorf("bybit = %+v", first)
	}
	if age := first.NewestSettlementAgeSeconds; age == nil || *age < 90 || *age > 100 {
		t.Errorf("newest settlement age = %v", age)
	}
	if second.ExchangeID != "okx" || second.Reported || second.NewestSettlementAgeSeconds != nil {
		t.Errorf("a venue nothing was reported of = %+v", second)
	}
}

// A Redis that cannot be read does not make the API unhealthy, and what went
// wrong is not told to a caller that has not signed in.
func TestHealthAnswersWhenTheFundingHistoryCannotBeRead(t *testing.T) {
	h := NewHandler(historyRegistry(), &mockStore{},
		WithFundingHistoryStatus(historyStatuses{err: errors.New("dial tcp 10.0.0.7:6379: refused")}))
	got := health(t, h)
	if got.Status != "ok" || got.FundingHistoryError != "unavailable" || got.FundingHistory != nil {
		t.Errorf("health = %+v", got)
	}
}

// Without a funding history, health is the status and the environment, and
// nothing else: it needs no sign-in.
func TestHealthWithoutAFundingHistoryIsOnlyTheStatusAndTheEnvironment(t *testing.T) {
	h := NewHandler(historyRegistry(), &mockStore{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	var reply struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Data) != 2 || reply.Data["status"] != "ok" || reply.Data["environment"] != "prod" {
		t.Errorf("health = %v, want only the status and the environment (prod, as a handler told nothing says)", reply.Data)
	}
}
