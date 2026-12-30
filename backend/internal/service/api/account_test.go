package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
)

type mockUserStore struct {
	mu           sync.Mutex
	usersByID    map[string]*domain.User
	usersByEmail map[string]*domain.User
	credsByUser  map[string][]domain.ExchangeCredential
	nextCredID   int
}

func newMockUserStore() *mockUserStore {
	return &mockUserStore{
		usersByID:    make(map[string]*domain.User),
		usersByEmail: make(map[string]*domain.User),
		credsByUser:  make(map[string][]domain.ExchangeCredential),
		nextCredID:   1,
	}
}

func (m *mockUserStore) GetUserByEmail(_ context.Context, email string) (*domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.usersByEmail[email]
	if u == nil {
		return nil, nil
	}
	cp := *u
	return &cp, nil
}

func (m *mockUserStore) GetUserByID(_ context.Context, id string) (*domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.usersByID[id]
	if u == nil {
		return nil, nil
	}
	cp := *u
	return &cp, nil
}

func (m *mockUserStore) CreateUser(_ context.Context, u *domain.User) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u.ID == "" {
		u.ID = "user-created"
	}
	m.usersByID[u.ID] = u
	m.usersByEmail[u.Email] = u
	return nil
}

func (m *mockUserStore) ListExchangeCredentialsByUserID(_ context.Context, userID string) ([]domain.ExchangeCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.credsByUser[userID]
	out := make([]domain.ExchangeCredential, len(items))
	copy(out, items)
	return out, nil
}

func (m *mockUserStore) ListExchangeCredentials(_ context.Context) ([]domain.ExchangeCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]domain.ExchangeCredential, 0)
	for _, creds := range m.credsByUser {
		items = append(items, creds...)
	}
	return items, nil
}

func (m *mockUserStore) GetExchangeCredentialByID(_ context.Context, userID, credentialID string) (*domain.ExchangeCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.credsByUser[userID] {
		if c.ID == credentialID {
			cp := c
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *mockUserStore) CreateExchangeCredential(_ context.Context, c *domain.ExchangeCredential) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.IsDefault {
		for i := range m.credsByUser[c.UserID] {
			if m.credsByUser[c.UserID][i].ExchangeID == c.ExchangeID {
				m.credsByUser[c.UserID][i].IsDefault = false
			}
		}
	}
	c.ID = "cred-" + strconv.Itoa(m.nextCredID)
	m.nextCredID++
	c.CreatedAt = time.Now().UTC()
	c.UpdatedAt = c.CreatedAt
	m.credsByUser[c.UserID] = append(m.credsByUser[c.UserID], *c)
	return nil
}

func (m *mockUserStore) UpdateExchangeCredential(_ context.Context, c *domain.ExchangeCredential) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.credsByUser[c.UserID]
	idx := -1
	for i := range items {
		if items[i].ID == c.ID {
			idx = i
			break
		}
	}
	if idx == -1 {
		return false, nil
	}

	if c.IsDefault {
		for i := range items {
			if items[i].ExchangeID == c.ExchangeID && items[i].ID != c.ID {
				items[i].IsDefault = false
			}
		}
	}

	items[idx].ExchangeID = c.ExchangeID
	items[idx].Title = c.Title
	items[idx].APIKey = c.APIKey
	items[idx].APISecret = c.APISecret
	items[idx].Passphrase = c.Passphrase
	items[idx].IsDefault = c.IsDefault
	items[idx].UpdatedAt = time.Now().UTC()
	if c.VenueAccountID != "" {
		items[idx].VenueAccountID = c.VenueAccountID
	}
	if c.Check != nil {
		items[idx].Check = c.Check
	}
	m.credsByUser[c.UserID] = items
	return true, nil
}

func (m *mockUserStore) DeleteExchangeCredential(_ context.Context, userID, credentialID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.credsByUser[userID]
	for i := range items {
		if items[i].ID == credentialID {
			m.credsByUser[userID] = append(items[:i], items[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func (m *mockUserStore) GetWorkspaces(_ context.Context, _ string) ([]domain.ArbitrageWorkspace, error) {
	return []domain.ArbitrageWorkspace{}, nil
}

func (m *mockUserStore) SaveWorkspaces(_ context.Context, _ string, _ []domain.ArbitrageWorkspace) error {
	return nil
}

var _ store.UserStore = (*mockUserStore)(nil)

func newAccountHandler(us store.UserStore) *Handler {
	// The token these tests send is for this user, and requireAuth looks the user
	// up (issue #112): a test that does not say otherwise has one.
	if m, ok := us.(*mockUserStore); ok {
		m.mu.Lock()
		if m.usersByID["test-user-id"] == nil {
			m.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "test@example.com"}
		}
		m.mu.Unlock()
	}
	reg := base.NewRegistry()
	st := &mockStore{}
	return NewHandler(reg, st, WithUserStore(us), WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour), WithTokenDenylist(newFakeDenylist()))
}

func TestGetAccount(t *testing.T) {
	us := newMockUserStore()
	us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "acc@example.com"}
	h := newAccountHandler(us)

	req := newAuthRequest(http.MethodGet, "/v1/account", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestExchangeCredentialLifecycle(t *testing.T) {
	us := newMockUserStore()
	us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "acc@example.com"}
	h := newAccountHandler(us)

	createBody := `{"exchange_id":"okx","title":"Main","api_key":"key123456","api_secret":"secret123","passphrase":"pass123","is_default":true}`
	createReq := newAuthRequest(http.MethodPost, "/v1/account/credentials", bytes.NewBufferString(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	listReq := newAuthRequest(http.MethodGet, "/v1/account/credentials", nil)
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", listRec.Code)
	}

	var listEnvelope struct {
		Data []exchangeCredentialView `json:"data"`
	}
	if err := json.NewDecoder(listRec.Body).Decode(&listEnvelope); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listEnvelope.Data) != 1 {
		t.Fatalf("expected 1 credential, got %d", len(listEnvelope.Data))
	}
	credentialID := listEnvelope.Data[0].ID

	updateBody := `{"exchange_id":"okx","title":"Updated","api_key":"key-updated","api_secret":"secret-updated","passphrase":"pass-updated","is_default":false}`
	updateReq := newAuthRequest(http.MethodPut, "/v1/account/credentials/"+credentialID, bytes.NewBufferString(updateBody))
	updateReq.Header.Set("Content-Type", "application/json")
	updateRec := httptest.NewRecorder()
	h.ServeHTTP(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", updateRec.Code, updateRec.Body.String())
	}

	deleteReq := newAuthRequest(http.MethodDelete, "/v1/account/credentials/"+credentialID, nil)
	deleteRec := httptest.NewRecorder()
	h.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", deleteRec.Code)
	}
}

func TestCreateExchangeCredential_RequiresPassphraseForOKX(t *testing.T) {
	us := newMockUserStore()
	us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "acc@example.com"}
	h := newAccountHandler(us)

	body := `{"exchange_id":"okx","title":"Main","api_key":"key123456","api_secret":"secret123","is_default":true}`
	req := newAuthRequest(http.MethodPost, "/v1/account/credentials", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// An Aster or Hyperliquid credential is the main wallet's address and the API
// wallet's private key (issues #243, #246). One that is not that, the main wallet's own key above all,
// is not stored, and the refusal does not repeat the key.
func TestCreateExchangeCredential_TwoWallets(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	secret := hex.EncodeToString(crypto.FromECDSA(key))
	own := crypto.PubkeyToAddress(key.PublicKey).Hex()
	const wallet = "0x1111111111111111111111111111111111111111"

	for name, tc := range map[string]struct {
		account, secret string
		status          int
		want            string
	}{
		"good":                  {wallet, secret, http.StatusCreated, ""},
		"the main wallet's key": {own, secret, http.StatusBadRequest, "never of the main wallet"},
		"a key as the address":  {secret, secret, http.StatusBadRequest, "main wallet's address"},
		"an address as the key": {wallet, wallet, http.StatusBadRequest, "API wallet's private key"},
		"an exchange-style key": {"abcdef123456", "secret123", http.StatusBadRequest, "main wallet's address"},
	} {
		for venue := range walletCredentialChecks {
			t.Run(venue+"/"+name, func(t *testing.T) {
				us := newMockUserStore()
				us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "acc@example.com"}
				body := `{"exchange_id":"` + venue + `","title":"Main","api_key":"` + tc.account + `","api_secret":"` + tc.secret + `"}`
				rec := serveCredential(t, us, http.MethodPost, "/v1/account/credentials", body)
				if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.want) {
					t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), secret) {
					t.Errorf("the reply holds the key: %s", rec.Body.String())
				}
			})
		}
	}
}

// A WhiteBIT credential is a key and a secret, with no passphrase: one sent is
// not stored.
func TestCreateExchangeCredential_WhiteBIT(t *testing.T) {
	us := newMockUserStore()
	us.usersByID["test-user-id"] = &domain.User{ID: "test-user-id", Email: "acc@example.com"}
	rec := serveCredential(t, us, http.MethodPost, "/v1/account/credentials",
		`{"exchange_id":"whitebit","title":"Main","api_key":"made-up-api-key","api_secret":"made-up-secret","passphrase":"not-used"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	stored, err := us.ListExchangeCredentialsByUserID(context.Background(), "test-user-id")
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored %d, err %v", len(stored), err)
	}
	if c := stored[0]; c.ExchangeID != "whitebit" || c.APIKey != "made-up-api-key" || c.APISecret != "made-up-secret" || c.Passphrase != "" {
		t.Errorf("stored %+v", c.ExchangeID)
	}
}

// storedCredential is what the tests below seed: the values no response may carry.
func storedCredential(exchangeID string) domain.ExchangeCredential {
	c := domain.ExchangeCredential{
		ID:         "cred-1",
		UserID:     "test-user-id",
		ExchangeID: exchangeID,
		Title:      "Main",
		APIKey:     "stored-api-key-abcd",
		APISecret:  "stored-secret-value",
		IsDefault:  true,
	}
	if exchangeID == "okx" {
		c.Passphrase = "stored-passphrase"
	}
	return c
}

func serveCredential(t *testing.T, us *mockUserStore, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := newAuthRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newAccountHandler(us).ServeHTTP(rec, req)
	return rec
}

// assertNoSecret fails if a response body holds any of the values, or names a
// field that would carry one.
func assertNoSecret(t *testing.T, body string, values ...string) {
	t.Helper()
	for _, v := range append(values, "api_secret", `"passphrase"`) {
		if v != "" && strings.Contains(body, v) {
			t.Errorf("response holds %q: %s", v, body)
		}
	}
}

func TestListExchangeCredentials_ServesNoSecret(t *testing.T) {
	us := newMockUserStore()
	c := storedCredential("okx")
	us.credsByUser[c.UserID] = []domain.ExchangeCredential{c}

	rec := serveCredential(t, us, http.MethodGet, "/v1/account/credentials", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	assertNoSecret(t, rec.Body.String(), c.APIKey, c.APISecret, c.Passphrase)
	if want := `"api_key":"********abcd"`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("response lacks %s: %s", want, rec.Body.String())
	}
}

func TestCreateExchangeCredential_ServesNoSecret(t *testing.T) {
	us := newMockUserStore()
	rec := serveCredential(t, us, http.MethodPost, "/v1/account/credentials",
		`{"exchange_id":"okx","title":"Main","api_key":"new-api-key-wxyz","api_secret":"new-secret-value","passphrase":"new-passphrase"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	assertNoSecret(t, rec.Body.String(), "new-api-key-wxyz", "new-secret-value", "new-passphrase")

	got := us.credsByUser["test-user-id"][0]
	if got.APIKey != "new-api-key-wxyz" || got.APISecret != "new-secret-value" || got.Passphrase != "new-passphrase" {
		t.Errorf("stored values differ from the ones sent: %+v", got)
	}
}

func TestCreateExchangeCredential_RejectsMaskedKey(t *testing.T) {
	us := newMockUserStore()
	rec := serveCredential(t, us, http.MethodPost, "/v1/account/credentials",
		`{"exchange_id":"bybit","title":"Main","api_key":"********abcd","api_secret":"new-secret-value"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if n := len(us.credsByUser["test-user-id"]); n != 0 {
		t.Errorf("stored %d credentials, want none", n)
	}
}

func TestUpdateExchangeCredential(t *testing.T) {
	type values struct{ exchangeID, apiKey, secret, passphrase string }
	const (
		oldKey    = "stored-api-key-abcd"
		oldSecret = "stored-secret-value"
		oldPass   = "stored-passphrase"
		mask      = "********abcd"
	)
	unchanged := values{"okx", oldKey, oldSecret, oldPass}

	tests := []struct {
		name string
		from string // exchange of the stored credential
		body string // fields sent beside the title
		code int
		want values
	}{
		{"nothing but the exchange", "okx", `"exchange_id":"okx"`, 200, unchanged},
		{"empty fields", "okx", `"exchange_id":"okx","api_key":"","api_secret":"","passphrase":""`, 200, unchanged},
		{"key sent back masked", "okx", `"exchange_id":"okx","api_key":"` + mask + `"`, 200, unchanged},
		{"key sent again in full", "okx", `"exchange_id":"okx","api_key":"` + oldKey + `"`, 200, unchanged},
		{"exchange in another case", "okx", `"exchange_id":" OKX "`, 200, unchanged},
		{"new secret", "okx", `"exchange_id":"okx","api_key":"` + mask + `","api_secret":"next-secret"`, 200,
			values{"okx", oldKey, "next-secret", oldPass}},
		{"new passphrase", "okx", `"exchange_id":"okx","passphrase":"next-pass"`, 200,
			values{"okx", oldKey, oldSecret, "next-pass"}},
		{"new key with its secret", "bybit", `"exchange_id":"bybit","api_key":"next-key","api_secret":"next-secret"`, 200,
			values{"bybit", "next-key", "next-secret", ""}},
		{"new key without a secret", "bybit", `"exchange_id":"bybit","api_key":"next-key"`, 400,
			values{"bybit", oldKey, oldSecret, ""}},
		{"new okx key without a passphrase", "okx", `"exchange_id":"okx","api_key":"next-key","api_secret":"next-secret"`, 400, unchanged},
		{"mask of another key", "okx", `"exchange_id":"okx","api_key":"********zzzz","api_secret":"next-secret","passphrase":"next-pass"`, 400, unchanged},
		{"new exchange with nothing", "okx", `"exchange_id":"bybit"`, 400, unchanged},
		{"new exchange with the masked key", "okx", `"exchange_id":"bybit","api_key":"` + mask + `","api_secret":"next-secret"`, 400, unchanged},
		{"new exchange without a secret", "okx", `"exchange_id":"bybit","api_key":"next-key"`, 400, unchanged},
		{"new exchange with new values", "okx", `"exchange_id":"bybit","api_key":"next-key","api_secret":"next-secret"`, 400, unchanged},
		{"to okx without a passphrase", "bybit", `"exchange_id":"okx","api_key":"next-key","api_secret":"next-secret"`, 400,
			values{"bybit", oldKey, oldSecret, ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			us := newMockUserStore()
			c := storedCredential(tt.from)
			us.credsByUser[c.UserID] = []domain.ExchangeCredential{c}

			rec := serveCredential(t, us, http.MethodPut, "/v1/account/credentials/"+c.ID,
				`{"title":"Updated",`+tt.body+`}`)
			if rec.Code != tt.code {
				t.Fatalf("expected %d, got %d: %s", tt.code, rec.Code, rec.Body.String())
			}
			got := us.credsByUser[c.UserID][0]
			if v := (values{got.ExchangeID, got.APIKey, got.APISecret, got.Passphrase}); v != tt.want {
				t.Errorf("stored %+v, want %+v", v, tt.want)
			}
			if rec.Code == http.StatusOK {
				assertNoSecret(t, rec.Body.String(), oldKey, oldSecret, oldPass, "next-secret", "next-pass")
			}
		})
	}
}

func TestUpdateExchangeCredential_AnotherUsersIsNotFound(t *testing.T) {
	us := newMockUserStore()
	c := storedCredential("bybit")
	c.UserID = "someone-else"
	us.credsByUser[c.UserID] = []domain.ExchangeCredential{c}

	rec := serveCredential(t, us, http.MethodPut, "/v1/account/credentials/"+c.ID,
		`{"exchange_id":"bybit","title":"Taken"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := us.credsByUser[c.UserID][0]; got != c {
		t.Errorf("another user's credential changed: %+v", got)
	}
}

func TestMaskAPIKey(t *testing.T) {
	for key, want := range map[string]string{
		"":                    "********",
		"short":               "********",
		"elevenchars":         "********",
		"twelve-chars":        "********hars",
		"stored-api-key-abcd": "********abcd",
	} {
		if got := maskAPIKey(key); got != want {
			t.Errorf("maskAPIKey(%q) = %q, want %q", key, got, want)
		}
	}
}

// A credential that a position refers to cannot be deleted, and the answer says
// so instead of looking like a failure worth retrying (issue #147).
func TestDeleteExchangeCredential_InUseByAPosition(t *testing.T) {
	us := newMockUserStore()
	c := storedCredential("bybit")
	us.usersByID[c.UserID] = &domain.User{ID: c.UserID, Email: "test@example.com"}
	us.credsByUser[c.UserID] = []domain.ExchangeCredential{c}

	rec := httptest.NewRecorder()
	newAccountHandler(undeletableUserStore{us}).ServeHTTP(rec, newAuthRequest(http.MethodDelete, "/v1/account/credentials/"+c.ID, nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", rec.Code, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "credential_in_use" || !strings.Contains(resp.Error.Message, "positions refer to this credential") {
		t.Errorf("error %+v, want credential_in_use saying that positions refer to it", resp.Error)
	}
}
