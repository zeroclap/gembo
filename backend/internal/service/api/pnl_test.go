package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

type mockPnLStore struct {
	fills   []domain.Fill
	reports map[string]domain.PositionPnL // keyed by position ID
}

var _ store.PnLStore = (*mockPnLStore)(nil)

func (m *mockPnLStore) SaveFill(context.Context, *domain.Fill) error { return nil }
func (m *mockPnLStore) ListFills(_ context.Context, userID, positionID string) ([]domain.Fill, error) {
	var out []domain.Fill
	for _, f := range m.fills {
		if f.UserID == userID && f.PositionID == positionID {
			out = append(out, f)
		}
	}
	return out, nil
}
func (m *mockPnLStore) ClaimedTrades(context.Context, string, string, string) (map[string]bool, map[string]bool, error) {
	return nil, nil, nil
}
func (m *mockPnLStore) SavePositionPnL(_ context.Context, _ string, r *domain.PositionPnL) error {
	m.reports[r.PositionID] = *r
	return nil
}
func (m *mockPnLStore) ListPositionPnL(context.Context, string) ([]domain.PositionPnL, error) {
	var out []domain.PositionPnL
	for _, r := range m.reports {
		out = append(out, r)
	}
	return out, nil
}
func (m *mockPnLStore) PositionsNeedingPnL(context.Context, time.Time) ([]domain.PositionRef, error) {
	return nil, nil
}

// pnlHandler holds one closed position that made 10 on the long leg, lost 6 on
// the short one, paid 0.4 in fees and received 1 in funding.
func pnlHandler(t *testing.T) (*Handler, *mockPositionStore, *mockPnLStore) {
	t.Helper()
	ps := newMockPositionStore()
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	ps.positions["pos-1"] = &domain.Position{
		ID: "pos-1", UserID: "test-user-id", Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusClosed, ArbitrageType: domain.ArbitrageTypeSpread,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
		LongContractSize: decimal.NewFromInt(1), ShortContractSize: decimal.NewFromInt(1),
	}
	pnls := &mockPnLStore{reports: map[string]domain.PositionPnL{}}
	add := func(id, venue, leg, action, price string) {
		ps.orders["pos-1"] = append(ps.orders["pos-1"], domain.ExchangeOrder{
			ID: id, UserID: "test-user-id", PositionID: "pos-1", ExchangeID: venue, ExchangeOrderID: "v-" + id,
			Leg: leg, Action: action, Status: "closed",
			RequestedQty: decimal.NewFromInt(1), FilledQty: decimal.NewFromInt(1),
		})
		pnls.fills = append(pnls.fills, domain.Fill{
			UserID: "test-user-id", PositionID: "pos-1", OrderID: id, ExchangeID: venue, TradeID: "t-" + id,
			Leg: leg, Action: action, Price: decimal.RequireFromString(price), Qty: decimal.NewFromInt(1),
			ContractSize: decimal.NewFromInt(1), FeeCost: decimal.RequireFromString("0.1"), FeeCurrency: "USDT",
			FilledAt: at,
		})
	}
	add("a", "bybit", "long", "open", "100")
	add("b", "okx", "short", "open", "102")
	add("c", "bybit", "long", "close", "110")
	add("d", "okx", "short", "close", "108")
	ps.funding["pos-1"] = []domain.FundingPayment{{
		UserID: "test-user-id", PositionID: "pos-1", ExchangeID: "okx", Leg: "short",
		Payment: decimal.NewFromInt(1), FundedAt: at,
	}}

	h := newTestHandler(ps, &mockStore{})
	WithPnLStore(pnls)(h)
	return h, ps, pnls
}

func call(t *testing.T, h *Handler, method, target string, out any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest(method, target, nil))
	if rec.Code == http.StatusOK && out != nil {
		body := struct{ Data any }{Data: out}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s: %v: %s", method, target, err, rec.Body)
		}
	}
	return rec.Code
}

func TestGetPositionPnL(t *testing.T) {
	h, _, pnls := pnlHandler(t)

	var got positionPnLResponse
	if code := call(t, h, http.MethodGet, "/v1/positions/pos-1/pnl", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if !got.Complete || got.Net.String() != "4.6" || got.Funding.String() != "1" || got.Currency != "USDT" || len(got.Fills) != 4 {
		t.Errorf("pnl = %+v with %d fills", got.PositionPnL, len(got.Fills))
	}
	if len(pnls.reports) != 0 {
		t.Error("a read stored something")
	}
	if code := call(t, h, http.MethodGet, "/v1/positions/nope/pnl", nil); code != http.StatusNotFound {
		t.Errorf("unknown position: status %d", code)
	}
}

func TestRecomputeThenSummarize(t *testing.T) {
	h, ps, pnls := pnlHandler(t)
	// Nothing was sent for this one, so it has no P&L to compute.
	ps.positions["pos-2"] = &domain.Position{
		ID: "pos-2", UserID: "test-user-id", Symbol: "ETH/USDT:USDT", Status: domain.PositionStatusFailed,
	}

	var before domain.PnLSummary
	if code := call(t, h, http.MethodGet, "/v1/pnl/summary", &before); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if len(before.Total) != 0 || !slices.Equal(before.NotComputed, []string{"pos-1"}) {
		t.Errorf("before a recompute: %+v", before)
	}

	var recomputed pnlRecomputeResponse
	if code := call(t, h, http.MethodPost, "/v1/pnl/recompute", &recomputed); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if recomputed.Recomputed != 1 || len(recomputed.Incomplete) != 0 || len(pnls.reports) != 1 {
		t.Errorf("recompute = %+v, stored %d", recomputed, len(pnls.reports))
	}

	var after domain.PnLSummary
	if code := call(t, h, http.MethodGet, "/v1/pnl/summary?from=2026-03-10&to=2026-03-10", &after); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if len(after.Total) != 1 || after.Total[0].Net.String() != "4.6" || len(after.NotComputed) != 0 ||
		len(after.ByVenue) != 2 || len(after.ByStrategy) != 1 || after.ByStrategy[0].Key != "spread" || after.ByDay[0].Key != "2026-03-10" {
		t.Errorf("summary = %+v", after)
	}

	for _, query := range []string{"from=yesterday", "to=2026-13-01", "from=2026-03-11&to=2026-03-10"} {
		if code := call(t, h, http.MethodGet, "/v1/pnl/summary?"+query, nil); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", query, code)
		}
	}
}

func TestPnLNeedsAStoreAndAToken(t *testing.T) {
	bare := newTestHandler(newMockPositionStore(), &mockStore{})
	for _, route := range []struct{ method, target string }{
		{http.MethodGet, "/v1/positions/pos-1/pnl"},
		{http.MethodGet, "/v1/pnl/summary"},
		{http.MethodPost, "/v1/pnl/recompute"},
	} {
		if code := call(t, bare, route.method, route.target, nil); code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without a store: status %d", route.method, route.target, code)
		}
		rec := httptest.NewRecorder()
		bare.ServeHTTP(rec, httptest.NewRequest(route.method, route.target, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: status %d", route.method, route.target, rec.Code)
		}
	}
}
