package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// ---------------------------------------------------------------------------
// Mock PositionStore
// ---------------------------------------------------------------------------

type mockPositionStore struct {
	mu        sync.Mutex
	positions map[string]*domain.Position
	orders    map[string][]domain.ExchangeOrder
	funding   map[string][]domain.FundingPayment
	// deals and events are what was written of them; a position keeps its deal
	// after it is deleted.
	deals  map[string]*domain.Deal
	events []domain.DealEvent
	// pnls is the stored P&L a read of deals finds, and filters what it was
	// asked for.
	pnls    map[string]domain.PositionPnL
	filters []domain.DealFilter
	// refusals are the keys of the refused deals, and refusedErr fails a write
	// of one.
	refusals   map[string]bool
	refusedErr error
}

func newMockPositionStore() *mockPositionStore {
	return &mockPositionStore{
		positions: make(map[string]*domain.Position),
		orders:    make(map[string][]domain.ExchangeOrder),
		funding:   make(map[string][]domain.FundingPayment),
		deals:     make(map[string]*domain.Deal),
		pnls:      make(map[string]domain.PositionPnL),
		refusals:  make(map[string]bool),
	}
}

func (m *mockPositionStore) record(events []domain.DealEvent) {
	for _, e := range events {
		e.ID = int64(len(m.events) + 1)
		if p, ok := m.positions[e.PositionID]; ok {
			e.DealID = p.DealID
		}
		m.events = append(m.events, e)
	}
}

// kinds is the kinds of the events written, in order.
func (m *mockPositionStore) kinds() []domain.DealEventKind {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.DealEventKind, len(m.events))
	for i, e := range m.events {
		out[i] = e.Kind
	}
	return out
}

func (m *mockPositionStore) CreatePositionWithDeal(_ context.Context, d *domain.Deal, p *domain.Position, created domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.ID = "pos-" + p.Symbol
	if p.UserID == "" {
		p.UserID = "test-user-id"
	}
	// A UUID, as the database gives, so that GET /v1/deals/{id} takes it.
	d.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.deals)+1)
	d.PositionID, d.State, d.CreatedAt = p.ID, domain.DealStateOf(p.Status), time.Now().UTC()
	p.DealID = d.ID
	m.positions[p.ID] = p
	copied := *d
	m.deals[d.ID] = &copied
	created.PositionID = p.ID
	m.record([]domain.DealEvent{created})
	return nil
}

// RecordLiquidation is position-manager's, and no route of the API's.
func (m *mockPositionStore) RecordLiquidation(context.Context, string, string,
	[]domain.LegLiquidation, ...domain.DealEvent) (bool, error) {
	return false, errors.New("the API records no liquidation")
}

func (m *mockPositionStore) AppendDealEvents(_ context.Context, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(events)
	return nil
}

// CreateRefusedDeal keeps a refused deal as the database would: one of each key,
// and at most perDay of a UTC day.
func (m *mockPositionStore) CreateRefusedDeal(_ context.Context, d *domain.Deal, refused domain.DealEvent, key string, perDay int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refusedErr != nil {
		return false, m.refusedErr
	}
	day := refused.At.Format(time.DateOnly)
	today := 0
	for _, other := range m.deals {
		if other.EndReason == domain.DealEndRefused && other.UserID == d.UserID && other.CreatedAt.Format(time.DateOnly) == day {
			today++
		}
	}
	if m.refusals[d.UserID+" "+key] || today >= perDay {
		return false, nil
	}
	m.refusals[d.UserID+" "+key] = true
	at := refused.At
	d.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.deals)+1)
	d.State, d.CreatedAt, d.EndedAt, d.EndReason = domain.DealStateFailed, at, &at, domain.DealEndRefused
	copied := *d
	m.deals[d.ID] = &copied
	refused.ID, refused.DealID = int64(len(m.events)+1), d.ID
	m.events = append(m.events, refused)
	return true, nil
}

// CreateArmedDeal stores an armed deal as the database would: at most most of
// them for a user.
func (m *mockPositionStore) CreateArmedDeal(_ context.Context, d *domain.Deal, armed domain.DealEvent, most int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	waiting := 0
	for _, other := range m.deals {
		if other.UserID == d.UserID && other.State == domain.DealStateArmed {
			waiting++
		}
	}
	if waiting >= most {
		return false, nil
	}
	d.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.deals)+1)
	d.State, d.CreatedAt = domain.DealStateArmed, armed.At
	copied := *d
	m.deals[d.ID] = &copied
	armed.ID, armed.DealID = int64(len(m.events)+1), d.ID
	m.events = append(m.events, armed)
	return true, nil
}

// CancelDeal ends a deal as the database would: only one that has not entered.
func (m *mockPositionStore) CancelDeal(_ context.Context, userID, id string, cancelled domain.DealEvent) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deals[id]
	if d == nil || d.UserID != userID || !d.State.Waiting() {
		return false, nil
	}
	at := cancelled.At
	d.State, d.EndedAt, d.EndReason = domain.DealStateCancelled, &at, string(domain.DealStateCancelled)
	cancelled.ID, cancelled.DealID = int64(len(m.events)+1), id
	m.events = append(m.events, cancelled)
	return true, nil
}

// record of a deal as the database would read it.
func (m *mockPositionStore) dealRecord(d domain.Deal) domain.DealRecord {
	rec := domain.DealRecord{Deal: d}
	for _, e := range m.events {
		if e.DealID == d.ID && e.UserID == d.UserID {
			rec.Events = append(rec.Events, e)
		}
	}
	if p := m.positions[d.PositionID]; p != nil {
		copied := *p
		rec.Position = &copied
		rec.Orders = slices.Clone(m.orders[p.ID])
		if r, ok := m.pnls[p.ID]; ok {
			rec.PnL = &r
		}
	} else {
		rec.Deal.PositionID = ""
	}
	return rec
}

func (m *mockPositionStore) ReadDeal(_ context.Context, userID, id string) (*domain.DealRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.deals {
		if d.UserID == userID && (d.ID == id || d.PositionID == id) {
			rec := m.dealRecord(*d)
			return &rec, nil
		}
	}
	return nil, nil
}

func (m *mockPositionStore) ReadDeals(_ context.Context, userID string, f domain.DealFilter) ([]domain.DealRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.filters = append(m.filters, f)
	out := []domain.DealRecord{}
	for _, d := range m.deals {
		if d.UserID != userID || (f.Strategy != "" && d.Strategy != f.Strategy) ||
			(len(f.States) > 0 && !slices.Contains(f.States, d.State)) ||
			(!f.From.IsZero() && d.CreatedAt.Before(f.From)) || (!f.Before.IsZero() && !d.CreatedAt.Before(f.Before)) {
			continue
		}
		rec := m.dealRecord(*d)
		rec.Orders = nil
		rec.Events = slices.DeleteFunc(rec.Events, func(e domain.DealEvent) bool { return !slices.Contains(f.EventKinds, e.Kind) })
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b domain.DealRecord) int { return b.Deal.CreatedAt.Compare(a.Deal.CreatedAt) })
	return out, nil
}

func (m *mockPositionStore) GetPosition(_ context.Context, userID, id string) (*domain.Position, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.positions[id]
	if !ok {
		return nil, nil
	}
	if p.UserID != "" && p.UserID != userID {
		return nil, nil
	}
	return p, nil
}

func (m *mockPositionStore) ListPositions(_ context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Position
	for _, p := range m.positions {
		if f.UserID != "" && p.UserID != f.UserID {
			continue
		}
		if f.Symbol != "" && p.Symbol != f.Symbol {
			continue
		}
		if len(f.Status) > 0 {
			match := false
			for _, s := range f.Status {
				if p.Status == s {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		out = append(out, *p)
	}
	return out, nil
}

func (m *mockPositionStore) ChangePosition(ctx context.Context, userID, id string, change store.PositionChange) (*domain.Position, error) {
	p, err := m.GetPosition(ctx, userID, id)
	if err != nil || p == nil {
		return nil, err
	}
	row := *p
	events, err := change(&row)
	if err != nil {
		return p, err
	}
	*p = row // the tests hold the stored value
	if err := m.UpdatePosition(ctx, p, events...); err != nil {
		return nil, err
	}
	return p, nil
}

func (m *mockPositionStore) UpdatePosition(_ context.Context, p *domain.Position, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.positions[p.ID] = p
	m.record(events)
	return nil
}

func (m *mockPositionStore) DeletePosition(_ context.Context, userID, id string, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.positions[id]
	if ok && p.UserID != "" && p.UserID != userID {
		return nil
	}
	m.record(events)
	if ok {
		if d := m.deals[p.DealID]; d != nil {
			d.State, d.EndReason = domain.DealStateCancelled, "cancelled"
		}
	}
	delete(m.positions, id)
	delete(m.orders, id)
	delete(m.funding, id)
	return nil
}

func (m *mockPositionStore) CreateOrder(_ context.Context, o *domain.ExchangeOrder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.UserID == "" {
		o.UserID = "test-user-id"
	}
	m.orders[o.PositionID] = append(m.orders[o.PositionID], *o)
	return nil
}

func (m *mockPositionStore) UpdateOrder(_ context.Context, o *domain.ExchangeOrder) error {
	return nil
}

func (m *mockPositionStore) ListUnresolvedOrders(_ context.Context) ([]domain.ExchangeOrder, error) {
	return nil, nil
}

// The API sends no order, so it has no fill to apply.
func (m *mockPositionStore) ListUnappliedOrders(context.Context) ([]domain.ExchangeOrder, error) {
	return nil, nil
}

func (m *mockPositionStore) ApplyFills(context.Context, string, *domain.Position, []string, ...domain.DealEvent) error {
	return errors.New("the API applies no fill")
}

func (m *mockPositionStore) ListOrdersByPosition(_ context.Context, userID, positionID string) ([]domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	orders := m.orders[positionID]
	if userID == "" {
		return orders, nil
	}
	out := make([]domain.ExchangeOrder, 0, len(orders))
	for _, o := range orders {
		if o.UserID == userID {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *mockPositionStore) CreateFundingPayment(_ context.Context, fp *domain.FundingPayment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fp.UserID == "" {
		fp.UserID = "test-user-id"
	}
	m.funding[fp.PositionID] = append(m.funding[fp.PositionID], *fp)
	return nil
}

func (m *mockPositionStore) CreateFundingPaymentIfNotExists(_ context.Context, fp *domain.FundingPayment) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, existing := range m.funding[fp.PositionID] {
		if fp.ExternalID != "" &&
			existing.ExternalID == fp.ExternalID &&
			existing.UserID == fp.UserID &&
			existing.ExchangeID == fp.ExchangeID {
			return false, nil
		}
	}

	if fp.UserID == "" {
		fp.UserID = "test-user-id"
	}
	m.funding[fp.PositionID] = append(m.funding[fp.PositionID], *fp)
	return true, nil
}

func (m *mockPositionStore) ListFundingPayments(_ context.Context, userID, positionID string) ([]domain.FundingPayment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	payments := m.funding[positionID]
	if userID == "" {
		return payments, nil
	}
	out := make([]domain.FundingPayment, 0, len(payments))
	for _, p := range payments {
		if p.UserID == userID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *mockPositionStore) SumFundingPnL(_ context.Context, _, _ string) (decimal.Decimal, error) {
	return decimal.Zero, nil
}

func (m *mockPositionStore) LatestFundingPayment(_ context.Context, _, _, _ string) (*domain.FundingPayment, error) {
	return nil, nil
}

// Verify interface compliance at compile time.
var (
	_ store.PositionStore = (*mockPositionStore)(nil)
	_ store.DealStore     = (*mockPositionStore)(nil)
)

// ---------------------------------------------------------------------------
// Mock Store (for arbitrage snapshot)
// ---------------------------------------------------------------------------

type mockStore struct {
	arbitrages []domain.Arbitrage
	markets    map[string]domain.Market
	tickers    map[string]domain.Ticker
	balances   []domain.Balance
}

func marketKey(exchangeID, symbol string) string { return exchangeID + "|" + symbol }

func (m *mockStore) SetMarket(_ context.Context, _ domain.Market) error { return nil }
func (m *mockStore) GetMarket(_ context.Context, exchangeID, symbol string) (*domain.Market, error) {
	if m.markets == nil {
		return nil, nil
	}
	if mk, ok := m.markets[marketKey(exchangeID, symbol)]; ok {
		copy := mk
		return &copy, nil
	}
	return nil, nil
}
func (m *mockStore) ListMarkets(_ context.Context, _ string) ([]domain.Market, error) {
	return nil, nil
}
func (m *mockStore) SetTicker(_ context.Context, _ domain.Ticker) error    { return nil }
func (m *mockStore) SetTickers(_ context.Context, _ []domain.Ticker) error { return nil }
func (m *mockStore) GetTicker(_ context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	if m.tickers == nil {
		return nil, nil
	}
	if tk, ok := m.tickers[marketKey(exchangeID, symbol)]; ok {
		copy := tk
		return &copy, nil
	}
	return nil, nil
}
func (m *mockStore) ListTickers(_ context.Context, _ string) ([]domain.Ticker, error) {
	return nil, nil
}
func (m *mockStore) SetFundingRate(_ context.Context, _ domain.FundingRate) error { return nil }
func (m *mockStore) SetFundingRates(_ context.Context, _ []domain.FundingRate) error {
	return nil
}
func (m *mockStore) GetFundingRate(_ context.Context, _, _ string) (*domain.FundingRate, error) {
	return nil, nil
}
func (m *mockStore) ListFundingRates(_ context.Context, _ string) ([]domain.FundingRate, error) {
	return nil, nil
}
func (m *mockStore) SetBalance(_ context.Context, _ domain.Balance) error { return nil }
func (m *mockStore) ListBalances(_ context.Context, userID, exchangeID string) ([]domain.Balance, error) {
	var out []domain.Balance
	for _, b := range m.balances {
		if b.UserID == userID && b.ExchangeID == exchangeID {
			out = append(out, b)
		}
	}
	return out, nil
}
func (m *mockStore) SetArbitrage(_ context.Context, _ domain.Arbitrage) error { return nil }
func (m *mockStore) WriteArbitrage(_ context.Context, _ store.ArbitrageBatch) error {
	return nil
}
func (m *mockStore) ListArbitrage(_ context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	return storetest.SelectArbitrage(m.arbitrages, q), nil
}
func (m *mockStore) GetArbitrage(_ context.Context, _ domain.ArbitrageType, _, _, _ string) (*domain.Arbitrage, error) {
	return nil, nil
}
func (m *mockStore) RemoveArbitrage(_ context.Context, _ domain.ArbitrageType, _, _, _ string) error {
	return nil
}
func (m *mockStore) FlushAll(_ context.Context) (int64, error) { return 0, nil }

var _ store.Store = (*mockStore)(nil)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newTestHandler(ps *mockPositionStore, st *mockStore) *Handler {
	reg := base.NewRegistry()
	var opts []HandlerOption
	us := newMockUserStore()
	// The user may resume the order guard unless a test says otherwise.
	us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "test@example.com", CanResume: true}
	us.credsByUser["test-user-id"] = []domain.ExchangeCredential{
		{ID: "cred-long", UserID: "test-user-id", ExchangeID: "bybit", Title: "Bybit", APIKey: "k", APISecret: "s", IsDefault: true},
		{ID: "cred-short", UserID: "test-user-id", ExchangeID: "okx", Title: "OKX", APIKey: "k", APISecret: "s", Passphrase: "p", IsDefault: true},
	}
	if ps != nil {
		opts = append(opts, WithPositionStore(ps), WithDealStore(ps), WithMarginTransferStore(&storetest.MarginTransfers{}))
	}
	opts = append(opts, WithUserStore(us))
	opts = append(opts, WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour), WithTokenDenylist(newFakeDenylist()))
	h := NewHandler(reg, st, opts...)
	// position-manager is listening unless a test says otherwise.
	h.signals = &fakeSignaler{listeners: 1}
	return h
}

func decodeResponse(t *testing.T, rec *httptest.ResponseRecorder) response {
	t.Helper()
	var resp response
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	return resp
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestCreatePosition_ValidRequest(t *testing.T) {
	ps := newMockPositionStore()
	// The size is checked against both venues' limits before it is stored
	// (issue #48), so the markets have to be there.
	st := newSizedStore("BTC/USDT:USDT", "61000",
		orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "5"}.market("bybit", "BTC/USDT:USDT"),
		orderRules{contractSize: "0.01", minAmount: "0.01", amountStep: "0.01"}.market("okx", "BTC/USDT:USDT"),
	)
	h := newTestHandler(ps, st)

	body := `{
		"symbol":"BTC/USDT:USDT",
		"long_exchange_id":"bybit",
		"long_credential_id":"cred-long",
		"short_exchange_id":"okx",
		"short_credential_id":"cred-short",
		"size_type":"price",
		"requested_size":"1000"
	}`
	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify the position was stored.
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.positions) != 1 {
		t.Fatalf("expected 1 position in store, got %d", len(ps.positions))
	}
	for _, p := range ps.positions {
		if p.Symbol != "BTC/USDT:USDT" {
			t.Errorf("expected symbol BTC/USDT:USDT, got %s", p.Symbol)
		}
		if p.Status != domain.PositionStatusPending {
			t.Errorf("expected status pending, got %s", p.Status)
		}
		if p.LongExchangeID != "bybit" {
			t.Errorf("expected long exchange bybit, got %s", p.LongExchangeID)
		}
		if p.ShortExchangeID != "okx" {
			t.Errorf("expected short exchange okx, got %s", p.ShortExchangeID)
		}
		if !p.RequestedSize.Equal(decimal.NewFromInt(1000)) {
			t.Errorf("expected size 1000, got %s", p.RequestedSize)
		}
	}
}

func TestCreatePosition_MissingSymbol(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	body := `{"long_exchange_id":"bybit","long_credential_id":"cred-long","short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"price","requested_size":"1000"}`
	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestCreatePosition_InvalidSizeType(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	body := `{"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","long_credential_id":"cred-long","short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"invalid","requested_size":"1000"}`
	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestCreatePosition_SameExchange(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	body := `{"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","long_credential_id":"cred-long","short_exchange_id":"bybit","short_credential_id":"cred-long","size_type":"price","requested_size":"1000"}`
	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestCreatePosition_NegativeSize(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	body := `{"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","long_credential_id":"cred-long","short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"price","requested_size":"-100"}`
	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestCreatePosition_ZeroSize(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	body := `{"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","long_credential_id":"cred-long","short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"quantity","requested_size":"0"}`
	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestListPositions_Empty(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("GET", "/v1/positions", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestListPositions_WithFilter(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	// Seed some positions.
	ps.positions["p1"] = &domain.Position{
		ID:     "p1",
		Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusOpen,
	}
	ps.positions["p2"] = &domain.Position{
		ID:     "p2",
		Symbol: "ETH/USDT:USDT",
		Status: domain.PositionStatusClosed,
	}

	req := newAuthRequest("GET", "/v1/positions?status=open", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestGetPosition_NotFound(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("GET", "/v1/positions/nonexistent", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestGetPosition_Found(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:     "p1",
		Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusOpen,
	}

	req := newAuthRequest("GET", "/v1/positions/p1", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClosePosition_NotFound(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("POST", "/v1/positions/nope/close", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestClosePosition_WrongStatus(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:     "p1",
		Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusPending,
	}

	req := newAuthRequest("POST", "/v1/positions/p1/close", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
}

func TestClosePosition_Success(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:     "p1",
		Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusOpen,
	}

	req := newAuthRequest("POST", "/v1/positions/p1/close", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify status changed.
	ps.mu.Lock()
	p := ps.positions["p1"]
	ps.mu.Unlock()
	if p.Status != domain.PositionStatusClosing {
		t.Errorf("expected status closing, got %s", p.Status)
	}
}

func TestListPositionOrders_Empty(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("GET", "/v1/positions/p1/orders", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestListPositionFunding_Empty(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("GET", "/v1/positions/p1/funding", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

func TestPositionRoutes_Unavailable_WithoutStore(t *testing.T) {
	st := &mockStore{}
	h := newTestHandler(nil, st) // No position store

	req := newAuthRequest("GET", "/v1/positions", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// Should 503 because position store is not configured.
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when positionStore is nil, got %d", rec.Code)
	}
}

func TestCreatePosition_InvalidJSON(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("POST", "/v1/positions", bytes.NewBufferString("{invalid"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestPreflightOpenPosition_MinNotionalFail(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{
		markets: map[string]domain.Market{
			marketKey("binance", "SOON/USDT:USDT"): {
				ExchangeID:    "binance",
				Symbol:        "SOON/USDT:USDT",
				NativeID:      "binance-SOON",
				AssetClass:    domain.AssetClassCrypto,
				TradingStatus: domain.TradingStatusTrading,
				ContractSize:  decimal.NewFromInt(1),
				MinAmount:     decimal.NewFromInt(1),
				MinCost:       decimal.NewFromInt(5),
				MinNotional:   decimal.NewFromInt(5),
			},
			marketKey("okx", "SOON/USDT:USDT"): {
				ExchangeID:    "okx",
				Symbol:        "SOON/USDT:USDT",
				NativeID:      "okx-SOON",
				AssetClass:    domain.AssetClassCrypto,
				TradingStatus: domain.TradingStatusTrading,
				ContractSize:  decimal.NewFromInt(1),
				MinAmount:     decimal.NewFromInt(1),
				MinCost:       decimal.NewFromInt(5),
				MinNotional:   decimal.NewFromInt(5),
			},
		},
		tickers: map[string]domain.Ticker{
			marketKey("binance", "SOON/USDT:USDT"): {
				ExchangeID: "binance",
				Symbol:     "SOON/USDT:USDT",
				Price:      decimal.NewFromInt(1),
			},
			marketKey("okx", "SOON/USDT:USDT"): {
				ExchangeID: "okx",
				Symbol:     "SOON/USDT:USDT",
				Price:      decimal.NewFromInt(1),
			},
		},
	}
	h := newTestHandler(ps, st)

	body := `{
		"symbol":"SOON/USDT:USDT",
		"long_exchange_id":"binance",
		"short_exchange_id":"okx",
		"size_type":"price",
		"requested_size":"4"
	}`
	req := newAuthRequest("POST", "/v1/positions/preflight-open", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := decodeResponse(t, rec)
	payload, ok := resp.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected payload type %T", resp.Data)
	}
	canOpen, ok := payload["can_open"].(bool)
	if !ok {
		t.Fatalf("missing can_open")
	}
	if canOpen {
		t.Fatalf("expected can_open=false")
	}
}

func TestPreflightOpenPosition_SteppedPass(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{
		markets: map[string]domain.Market{
			marketKey("binance", "SOON/USDT:USDT"): {
				ExchangeID:    "binance",
				Symbol:        "SOON/USDT:USDT",
				NativeID:      "binance-SOON",
				AssetClass:    domain.AssetClassCrypto,
				TradingStatus: domain.TradingStatusTrading,
				ContractSize:  decimal.NewFromInt(1),
				MinAmount:     decimal.NewFromInt(1),
				AmountStep:    decimal.NewFromInt(1),
				MinCost:       decimal.NewFromInt(5),
				MinNotional:   decimal.NewFromInt(5),
			},
			marketKey("okx", "SOON/USDT:USDT"): {
				ExchangeID:    "okx",
				Symbol:        "SOON/USDT:USDT",
				NativeID:      "okx-SOON",
				AssetClass:    domain.AssetClassCrypto,
				TradingStatus: domain.TradingStatusTrading,
				ContractSize:  decimal.NewFromInt(1),
				MinAmount:     decimal.NewFromInt(1),
				AmountStep:    decimal.NewFromInt(1),
				MinCost:       decimal.NewFromInt(5),
				MinNotional:   decimal.NewFromInt(5),
			},
		},
		tickers: map[string]domain.Ticker{
			marketKey("binance", "SOON/USDT:USDT"): {
				ExchangeID: "binance",
				Symbol:     "SOON/USDT:USDT",
				Price:      decimal.NewFromInt(1),
			},
			marketKey("okx", "SOON/USDT:USDT"): {
				ExchangeID: "okx",
				Symbol:     "SOON/USDT:USDT",
				Price:      decimal.NewFromInt(1),
			},
		},
	}
	h := newTestHandler(ps, st)

	body := `{
		"symbol":"SOON/USDT:USDT",
		"long_exchange_id":"binance",
		"short_exchange_id":"okx",
		"size_type":"price",
		"requested_size":"50",
		"portion_size":"10"
	}`
	req := newAuthRequest("POST", "/v1/positions/preflight-open", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := decodeResponse(t, rec)
	payload, ok := resp.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected payload type %T", resp.Data)
	}
	canOpen, ok := payload["can_open"].(bool)
	if !ok {
		t.Fatalf("missing can_open")
	}
	if !canOpen {
		t.Fatalf("expected can_open=true")
	}
}

func TestDeletePosition_Success(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:     "p1",
		Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusPending,
	}

	req := newAuthRequest("DELETE", "/v1/positions/p1", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify the position was removed.
	ps.mu.Lock()
	_, exists := ps.positions["p1"]
	ps.mu.Unlock()
	if exists {
		t.Fatal("expected position to be deleted from store")
	}
}

func TestDeletePosition_NotFound(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	req := newAuthRequest("DELETE", "/v1/positions/nonexistent", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestDeletePosition_NotPending(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:     "p1",
		Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusOpen,
	}

	req := newAuthRequest("DELETE", "/v1/positions/p1", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}

	// Verify the position still exists.
	ps.mu.Lock()
	_, exists := ps.positions["p1"]
	ps.mu.Unlock()
	if !exists {
		t.Fatal("expected position to still exist in store")
	}
}

func TestAdjustPositionSize_WrongStatus(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:                "p1",
		UserID:            "test-user-id",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusPending,
		LongContractSize:  decimal.NewFromInt(1),
		ShortContractSize: decimal.NewFromInt(1),
	}

	body := `{"action":"increase","delta_base_qty":"0.1"}`
	req := newAuthRequest("POST", "/v1/positions/p1/size", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdjustPositionSize_InvalidAction(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:                "p1",
		UserID:            "test-user-id",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongContractSize:  decimal.NewFromInt(1),
		ShortContractSize: decimal.NewFromInt(1),
	}

	body := `{"action":"grow","delta_base_qty":"0.1"}`
	req := newAuthRequest("POST", "/v1/positions/p1/size", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdjustPositionSize_ReduceExceedsPosition(t *testing.T) {
	ps := newMockPositionStore()
	st := &mockStore{}
	h := newTestHandler(ps, st)

	ps.positions["p1"] = &domain.Position{
		ID:                 "p1",
		UserID:             "test-user-id",
		Symbol:             "BTC/USDT:USDT",
		Status:             domain.PositionStatusOpen,
		LongContractSize:   decimal.NewFromInt(1),
		ShortContractSize:  decimal.NewFromInt(1),
		LongFilledBaseQty:  decimal.NewFromFloat(0.5),
		ShortFilledBaseQty: decimal.NewFromFloat(0.5),
	}

	body := `{"action":"reduce","delta_base_qty":"0.8"}`
	req := newAuthRequest("POST", "/v1/positions/p1/size", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}
