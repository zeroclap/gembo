package api

import (
	"context"
	"encoding/json"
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
)

type mockBalanceStore struct {
	mu       sync.Mutex
	balances map[string][]domain.Balance
}

func newMockBalanceStore() *mockBalanceStore {
	return &mockBalanceStore{balances: make(map[string][]domain.Balance)}
}

func (m *mockBalanceStore) SetMarket(context.Context, domain.Market) error { return nil }
func (m *mockBalanceStore) GetMarket(context.Context, string, string) (*domain.Market, error) {
	return nil, nil
}
func (m *mockBalanceStore) ListMarkets(context.Context, string) ([]domain.Market, error) {
	return nil, nil
}
func (m *mockBalanceStore) SetTicker(context.Context, domain.Ticker) error    { return nil }
func (m *mockBalanceStore) SetTickers(context.Context, []domain.Ticker) error { return nil }
func (m *mockBalanceStore) GetTicker(context.Context, string, string) (*domain.Ticker, error) {
	return nil, nil
}
func (m *mockBalanceStore) ListTickers(context.Context, string) ([]domain.Ticker, error) {
	return nil, nil
}
func (m *mockBalanceStore) SetFundingRate(context.Context, domain.FundingRate) error { return nil }
func (m *mockBalanceStore) SetFundingRates(context.Context, []domain.FundingRate) error {
	return nil
}
func (m *mockBalanceStore) GetFundingRate(context.Context, string, string) (*domain.FundingRate, error) {
	return nil, nil
}
func (m *mockBalanceStore) ListFundingRates(context.Context, string) ([]domain.FundingRate, error) {
	return nil, nil
}
func (m *mockBalanceStore) SetBalance(_ context.Context, b domain.Balance) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := b.UserID + ":" + b.ExchangeID
	m.balances[key] = append(m.balances[key], b)
	return nil
}
func (m *mockBalanceStore) ListBalances(_ context.Context, userID, exchangeID string) ([]domain.Balance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.balances[userID+":"+exchangeID]
	out := make([]domain.Balance, len(b))
	copy(out, b)
	return out, nil
}
func (m *mockBalanceStore) SetArbitrage(context.Context, domain.Arbitrage) error { return nil }
func (m *mockBalanceStore) WriteArbitrage(context.Context, store.ArbitrageBatch) error {
	return nil
}
func (m *mockBalanceStore) GetArbitrage(context.Context, domain.ArbitrageType, string, string, string) (*domain.Arbitrage, error) {
	return nil, nil
}
func (m *mockBalanceStore) ListArbitrage(context.Context, store.ArbitrageQuery) (store.ArbitragePage, error) {
	return store.ArbitragePage{}, nil
}
func (m *mockBalanceStore) RemoveArbitrage(context.Context, domain.ArbitrageType, string, string, string) error {
	return nil
}
func (m *mockBalanceStore) FlushAll(context.Context) (int64, error) { return 0, nil }

var _ store.Store = (*mockBalanceStore)(nil)

type staticExchange struct{ id string }

func (s *staticExchange) ID() string { return s.id }
func (s *staticExchange) Run(context.Context) error {
	return nil
}
func (s *staticExchange) Markets(context.Context) ([]domain.Market, error) { return nil, nil }
func (s *staticExchange) Tickers(context.Context, []string) (<-chan domain.Ticker, error) {
	ch := make(chan domain.Ticker)
	close(ch)
	return ch, nil
}
func (s *staticExchange) FundingRates(context.Context) (<-chan domain.FundingRate, error) {
	ch := make(chan domain.FundingRate)
	close(ch)
	return ch, nil
}

// newBalanceTestHandler returns a handler whose user has one credential on each
// exchange, with the id "cred-" and the exchange's, besides those given.
func newBalanceTestHandler(st store.Store, exchangeIDs []string, more ...domain.ExchangeCredential) *Handler {
	reg := base.NewRegistry()
	us := newMockUserStore()
	us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "test@example.com"}
	for _, id := range exchangeIDs {
		reg.Register(&staticExchange{id: id})
		us.credsByUser["test-user-id"] = append(us.credsByUser["test-user-id"],
			domain.ExchangeCredential{ID: "cred-" + id, UserID: "test-user-id", ExchangeID: id})
	}
	us.credsByUser["test-user-id"] = append(us.credsByUser["test-user-id"], more...)
	return NewHandler(reg, st, WithUserStore(us), WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour), WithTokenDenylist(newFakeDenylist()))
}

// servedBalances asks the handler for target and returns each balance it serves
// as "exchange credential currency".
func servedBalances(t *testing.T, h *Handler, target string) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", target, rec.Code, rec.Body)
	}
	var envelope struct {
		Data []domain.Balance `json:"data"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	served := make([]string, 0, len(envelope.Data))
	for _, b := range envelope.Data {
		served = append(served, b.ExchangeID+" "+b.CredentialID+" "+b.Currency)
	}
	return served
}

// A removed credential's balances are still stored, but are not served, and
// those of the user's other credential on that exchange are (issue #154).
func TestBalancesOfARemovedCredentialAreNotServed(t *testing.T) {
	st := newMockBalanceStore()
	hold := func(credentialID, currency string) {
		t.Helper()
		err := st.SetBalance(context.Background(), domain.Balance{
			UserID: "test-user-id", CredentialID: credentialID, ExchangeID: "bybit", Currency: currency,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	hold("cred-gone", "USDT")
	hold("cred-gone", "BTC")
	hold("cred-bybit", "USDT")
	h := newBalanceTestHandler(st, []string{"bybit"},
		domain.ExchangeCredential{ID: "cred-gone", UserID: "test-user-id", ExchangeID: "bybit"})

	want := []string{"bybit cred-gone BTC", "bybit cred-bybit USDT", "bybit cred-gone USDT"}
	if got := servedBalances(t, h, "/v1/balances"); !slices.Equal(got, want) {
		t.Fatalf("before the removal = %q, want %q", got, want)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest(http.MethodDelete, "/v1/account/credentials/cred-gone", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("remove the credential: status %d: %s", rec.Code, rec.Body)
	}

	kept := []string{"bybit cred-bybit USDT"}
	for _, target := range []string{"/v1/balances", "/v1/exchanges/bybit/balances"} {
		if got := servedBalances(t, h, target); !slices.Equal(got, kept) {
			t.Errorf("GET %s after the removal = %q, want %q", target, got, kept)
		}
	}

	// account-data-collector has not noticed yet.
	hold("cred-gone", "ETH")
	if got := servedBalances(t, h, "/v1/balances"); !slices.Equal(got, kept) {
		t.Errorf("after one more was stored = %q, want %q", got, kept)
	}
}

// A credential that was changed to another exchange leaves balances behind on
// the one it was for.
func TestBalancesOnACredentialsFormerExchangeAreNotServed(t *testing.T) {
	st := newMockBalanceStore()
	for _, exchangeID := range []string{"bybit", "okx"} {
		err := st.SetBalance(context.Background(), domain.Balance{
			UserID: "test-user-id", CredentialID: "cred-moved", ExchangeID: exchangeID, Currency: "USDT",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	h := newBalanceTestHandler(st, []string{"bybit", "okx"},
		domain.ExchangeCredential{ID: "cred-moved", UserID: "test-user-id", ExchangeID: "okx"})

	want := []string{"okx cred-moved USDT"}
	if got := servedBalances(t, h, "/v1/balances"); !slices.Equal(got, want) {
		t.Errorf("served = %q, want %q", got, want)
	}
}

func TestListAllBalances(t *testing.T) {
	st := newMockBalanceStore()
	now := time.Now().UTC()
	_ = st.SetBalance(context.Background(), domain.Balance{
		UserID:       "test-user-id",
		CredentialID: "cred-bybit",
		ExchangeID:   "bybit",
		Currency:     "USDT",
		Free:         decimal.RequireFromString("10"),
		Used:         decimal.RequireFromString("5"),
		Total:        decimal.RequireFromString("15"),
		UpdatedAt:    now,
	})
	_ = st.SetBalance(context.Background(), domain.Balance{
		UserID:       "test-user-id",
		CredentialID: "cred-okx",
		ExchangeID:   "okx",
		Currency:     "USDC",
		Free:         decimal.RequireFromString("20"),
		Used:         decimal.RequireFromString("0"),
		Total:        decimal.RequireFromString("20"),
		UpdatedAt:    now,
	})

	h := newBalanceTestHandler(st, []string{"bybit", "okx"})
	req := newAuthRequest(http.MethodGet, "/v1/balances", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var envelope struct {
		Data []domain.Balance `json:"data"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(envelope.Data) != 2 {
		t.Fatalf("expected 2 balances, got %d", len(envelope.Data))
	}
}

func TestListBalancesByExchange(t *testing.T) {
	st := newMockBalanceStore()
	now := time.Now().UTC()
	_ = st.SetBalance(context.Background(), domain.Balance{
		UserID:       "test-user-id",
		CredentialID: "cred-bybit",
		ExchangeID:   "bybit",
		Currency:     "USDT",
		Free:         decimal.RequireFromString("7"),
		Used:         decimal.RequireFromString("3"),
		Total:        decimal.RequireFromString("10"),
		UpdatedAt:    now,
	})
	_ = st.SetBalance(context.Background(), domain.Balance{
		UserID:       "test-user-id",
		CredentialID: "cred-okx",
		ExchangeID:   "okx",
		Currency:     "USDT",
		Free:         decimal.RequireFromString("100"),
		Used:         decimal.Zero,
		Total:        decimal.RequireFromString("100"),
		UpdatedAt:    now,
	})

	h := newBalanceTestHandler(st, []string{"bybit", "okx"})
	req := newAuthRequest(http.MethodGet, "/v1/exchanges/bybit/balances", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var envelope struct {
		Data []domain.Balance `json:"data"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(envelope.Data) != 1 {
		t.Fatalf("expected 1 balance for bybit, got %d", len(envelope.Data))
	}
	if envelope.Data[0].ExchangeID != "bybit" {
		t.Fatalf("expected bybit balance, got %s", envelope.Data[0].ExchangeID)
	}
}

func TestListBalancesByExchange_NotFound(t *testing.T) {
	h := newBalanceTestHandler(newMockBalanceStore(), []string{"bybit"})
	req := newAuthRequest(http.MethodGet, "/v1/exchanges/okx/balances", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d", rec.Code)
	}
}
