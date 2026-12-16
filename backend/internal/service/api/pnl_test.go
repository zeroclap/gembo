package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

type mockPnLStore struct {
	fills   []domain.Fill
	reports map[string]domain.PositionPnL // keyed by position ID
	offers  map[string]*domain.Offer      // of each position's deal, keyed the same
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
func (m *mockPnLStore) PositionOffer(_ context.Context, _, positionID string) (*domain.Offer, error) {
	return m.offers[positionID], nil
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
	pnls := &mockPnLStore{reports: map[string]domain.PositionPnL{}, offers: map[string]*domain.Offer{}}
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

// openedFromAnOffer gives pos-1 the offer it was opened from and the times of its
// life: it opened at 11:00 on 10 March and closed three hours later, as the spread
// monitor decided. The offer quoted 99 to buy and 103 to sell, a spread of 3.96 %.
func openedFromAnOffer(ps *mockPositionStore, pnls *mockPnLStore) {
	pnls.offers["pos-1"] = &domain.Offer{Schema: domain.OfferSchemaV1, Arbitrage: &domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Spread: &domain.SpreadArbitrage{
			BuyExchangeID: "bybit", SellExchangeID: "okx", BuyAsk: decimal.NewFromInt(99), SellBid: decimal.NewFromInt(103),
			SpreadPct: decimal.RequireFromString("3.96"),
		},
	}}
	opened := time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC)
	closed := opened.Add(3 * time.Hour)
	p := ps.positions["pos-1"]
	p.OpenedAt, p.ClosedAt, p.CloseReason = &opened, &closed, domain.CloseReasonTargetReached
}

// The summary sets the offer's quotes beside what was filled, and says how long the
// position was held, from what is stored (issue #208).
func TestPnLSummaryHasTheEntryAndHoldFigures(t *testing.T) {
	h, ps, pnls := pnlHandler(t)
	openedFromAnOffer(ps, pnls)
	if code := call(t, h, http.MethodPost, "/v1/pnl/recompute", nil); code != http.StatusOK {
		t.Fatalf("recompute: status %d", code)
	}

	var got domain.PnLSummary
	if code := call(t, h, http.MethodGet, "/v1/pnl/summary", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}

	if len(got.ByCloseReason) != 1 || got.ByCloseReason[0].Key != "target_reached" || got.ByCloseReason[0].Net.String() != "4.6" {
		t.Errorf("by close reason = %+v", got.ByCloseReason)
	}
	// Long filled at 100 against an ask of 99, short at 102 against a bid of 103: a
	// unit of base on each, worse than the quote by 1 each.
	if len(got.EntrySlippage) != 2 || got.EntrySlippage[0].Venue != "bybit" || got.EntrySlippage[1].Venue != "okx" ||
		got.EntrySlippage[0].SlippageBp.Round(2).String() != "101.01" || got.EntrySlippage[1].SlippageBp.Round(2).String() != "97.09" ||
		got.EntrySlippage[0].Legs != 1 {
		t.Errorf("entry slippage = %+v", got.EntrySlippage)
	}
	if len(got.EntrySpread) != 1 || got.EntrySpread[0].Strategy != domain.ArbitrageTypeSpread || got.EntrySpread[0].Positions != 1 ||
		got.EntrySpread[0].ExpectedPct.String() != "3.96" || got.EntrySpread[0].FilledPct.Round(4).String() != "1.9802" { // 2 / 101
		t.Errorf("entry spread = %+v", got.EntrySpread)
	}
	if got.HoldTime == nil || got.HoldTime.Positions != 1 || got.HoldTime.MeanSecs != 3*3600 ||
		len(got.HoldByCloseReason) != 1 || got.HoldByCloseReason[0].CloseReason != domain.CloseReasonTargetReached {
		t.Errorf("hold time = %+v, by close reason %+v", got.HoldTime, got.HoldByCloseReason)
	}
	if len(got.EntryLeftOut) != 0 || len(got.HoldLeftOut) != 0 {
		t.Errorf("left out: %v, %v", got.EntryLeftOut, got.HoldLeftOut)
	}

	// The days place an entry by its opening and a hold time by its closing.
	for _, tc := range []struct {
		query         string
		entries, held int
	}{
		{"from=2026-03-10&to=2026-03-10", 1, 1},
		{"from=2026-03-11", 0, 0},
		{"to=2026-03-09", 0, 0},
	} {
		var day domain.PnLSummary
		if code := call(t, h, http.MethodGet, "/v1/pnl/summary?"+tc.query, &day); code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.query, code)
		}
		held := 0
		if day.HoldTime != nil {
			held = day.HoldTime.Positions
		}
		if len(day.EntrySpread) != tc.entries || held != tc.held {
			t.Errorf("%s: %d entries, %d held; want %d, %d", tc.query, len(day.EntrySpread), held, tc.entries, tc.held)
		}
	}

	// A report stored before base quantities were kept cannot be weighted: it is
	// named, with the way to mend it, and no figure takes it in. Its hold time does
	// not depend on it.
	old := pnls.reports["pos-1"]
	old.Expected.Long.BaseQty = decimal.Zero
	pnls.reports["pos-1"] = old
	var after domain.PnLSummary
	if code := call(t, h, http.MethodGet, "/v1/pnl/summary", &after); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if len(after.EntrySlippage) != 0 || len(after.EntrySpread) != 0 || len(after.EntryLeftOut) != 1 ||
		after.EntryLeftOut[0].PositionID != "pos-1" || !strings.Contains(after.EntryLeftOut[0].Reason, "gembo pnl recompute") {
		t.Errorf("a report with no base quantity: slippage %+v, spread %+v, left out %+v", after.EntrySlippage, after.EntrySpread, after.EntryLeftOut)
	}
	if after.HoldTime == nil || after.HoldTime.Positions != 1 {
		t.Errorf("hold time of it = %+v", after.HoldTime)
	}
	if code := call(t, h, http.MethodPost, "/v1/pnl/recompute", nil); code != http.StatusOK {
		t.Fatalf("recompute: status %d", code)
	}
	var mended domain.PnLSummary
	call(t, h, http.MethodGet, "/v1/pnl/summary", &mended)
	if len(mended.EntrySlippage) != 2 || len(mended.EntryLeftOut) != 0 {
		t.Errorf("after a recompute: slippage %+v, left out %+v", mended.EntrySlippage, mended.EntryLeftOut)
	}
}

// A position made before the offer was kept has nothing to compare with: it is
// named in the entry figures and still counted in the sums.
func TestPnLSummaryNamesAPositionThatHasNoOffer(t *testing.T) {
	h, ps, pnls := pnlHandler(t)
	openedFromAnOffer(ps, pnls)
	pnls.offers["pos-1"] = &domain.Offer{Absent: domain.OfferLegacyEmpty}
	call(t, h, http.MethodPost, "/v1/pnl/recompute", nil)

	var got domain.PnLSummary
	if code := call(t, h, http.MethodGet, "/v1/pnl/summary", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if len(got.EntrySlippage) != 0 || len(got.EntryLeftOut) != 1 || !strings.Contains(got.EntryLeftOut[0].Reason, "no opportunity snapshot was taken at open") {
		t.Errorf("slippage %+v, left out %+v", got.EntrySlippage, got.EntryLeftOut)
	}
	if len(got.Total) != 1 || got.Total[0].Net.String() != "4.6" || got.HoldTime == nil {
		t.Errorf("the sums and the hold time still count it: %+v", got)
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
