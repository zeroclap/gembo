package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/apitoken"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

const (
	secret   = "admin-test-signing-key-0123456789abcdef"
	password = "correct horse battery staple"
)

type fakeUsers struct {
	mu   sync.Mutex
	byID map[string]*domain.User
	err  error
}

func (f *fakeUsers) GetUserByEmail(_ context.Context, email string) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.byID {
		if u.Email == email {
			cp := *u
			return &cp, f.err
		}
	}
	return nil, f.err
}

func (f *fakeUsers) GetUserByID(_ context.Context, id string) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.byID[id]; u != nil {
		cp := *u
		return &cp, f.err
	}
	return nil, f.err
}

type fakeDenylist struct {
	revoked map[string]bool
	users   map[string]time.Time
	err     error
}

func (f *fakeDenylist) Revoke(_ context.Context, id string, _ time.Time) error {
	f.revoked[id] = true
	return f.err
}

func (f *fakeDenylist) RevokeUser(_ context.Context, userID string, through time.Time, _ time.Duration) error {
	f.users[userID] = through
	return f.err
}

func (f *fakeDenylist) Lookup(_ context.Context, id, userID string) (store.TokenStatus, error) {
	return store.TokenStatus{Ended: f.revoked[id], UserCutoff: f.users[userID]}, f.err
}

// fakeMarket is market data that counts how often it was deleted.
type fakeMarket struct {
	keys    int64
	flushes int
	err     error
}

func (f *fakeMarket) FlushAll(context.Context) (int64, error) {
	f.flushes++
	return f.keys, f.err
}

type world struct {
	h      *Handler
	users  *fakeUsers
	deny   *fakeDenylist
	halts  *storetest.PlatformHalts
	guard  *fakeGuard
	market *fakeMarket
}

func newWorld(t *testing.T) *world {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{
		users: &fakeUsers{byID: map[string]*domain.User{
			"staff-1": {ID: "staff-1", Email: "staff@example.test", PasswordHash: string(hash), IsStaff: true},
			"user-1":  {ID: "user-1", Email: "user@example.test", PasswordHash: string(hash)},
		}},
		deny:   &fakeDenylist{revoked: map[string]bool{}, users: map[string]time.Time{}},
		halts:  &storetest.PlatformHalts{Emails: map[string]string{"staff-1": "staff@example.test"}},
		guard:  &fakeGuard{},
		market: &fakeMarket{keys: 17},
	}
	w.h, err = New(w.users, w.halts, w.guard.totals(), w.deny, w.market, WithJWTSecret(secret), WithEnvironment("ci"))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// token signs a user in without the login route.
func (w *world) token(t *testing.T, userID string) string {
	t.Helper()
	tok, err := apitoken.Issue(secret, apitoken.AdminAudience, userID, userID+"@example.test", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok.Signed
}

func (w *world) call(method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, r)
	return rec
}

func (w *world) staff(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return w.call(method, path, body, w.token(t, "staff-1"))
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder, status int) T {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d: %s", rec.Code, status, rec.Body)
	}
	var env struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	return env.Data
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var env struct {
		Error struct {
			Code, Message string
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code != status || env.Error.Code != code {
		t.Errorf("got %d %q (%s), want %d %q", rec.Code, env.Error.Code, env.Error.Message, status, code)
	}
}

// staffRoutes are the routes of the admin API and the gembo-admin command of
// each. None of them is the browser's.
var staffRoutes = map[string]string{
	"GET /v1/order-guard":         "gembo-admin guard totals",
	"GET /v1/health":              "gembo-admin health",
	"POST /v1/auth/login":         "gembo-admin auth login",
	"POST /v1/auth/logout":        "gembo-admin auth logout",
	"POST /v1/auth/logout-all":    "gembo-admin auth logout -everywhere",
	"GET /v1/account":             "gembo-admin auth status",
	"GET /v1/order-guard/halt":    "gembo-admin halt show",
	"POST /v1/order-guard/halt":   "gembo-admin halt",
	"PATCH /v1/order-guard/halt":  "gembo-admin halt change",
	"POST /v1/order-guard/resume": "gembo-admin resume",
	"GET /v1/order-guard/halts":   "gembo-admin halt history",
	"DELETE /v1/flush":            "gembo-admin flush",
}

// A route is added here when it is added to the table, with the command that
// asks it: a route anyone may reach is health and the sign-in, one a user who
// is no longer staff may reach is signing out, and every other is staff's.
func TestTheRouteList(t *testing.T) {
	var got, public, tokens []string
	for _, r := range newWorld(t).h.routes() {
		got = append(got, r.pattern)
		switch r.access {
		case forAnyone:
			public = append(public, r.pattern)
		case forTokens:
			tokens = append(tokens, r.pattern)
		}
		if _, ok := staffRoutes[r.pattern]; !ok {
			t.Errorf("route %q has no gembo-admin command listed", r.pattern)
		}
	}
	if len(got) != len(staffRoutes) {
		t.Errorf("routes = %v, want the %d listed", got, len(staffRoutes))
	}
	if !slices.Equal(public, []string{"GET /v1/health", "POST /v1/auth/login"}) {
		t.Errorf("public routes = %v", public)
	}
	if !slices.Equal(tokens, []string{"POST /v1/auth/logout", "POST /v1/auth/logout-all"}) {
		t.Errorf("routes of any token = %v", tokens)
	}
}

// Issue #398: a user who is not staff is refused everything, whatever they hold.
func TestOnlyStaffAreServed(t *testing.T) {
	w := newWorld(t)
	private, err := apitoken.Issue(secret, "", "staff-1", "staff@example.test", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := apitoken.Issue("another-signing-key-0123456789abcdefgh", apitoken.AdminAudience, "staff-1", "staff@example.test", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := apitoken.Issue(secret, apitoken.AdminAudience, "staff-1", "staff@example.test", time.Now().Add(-2*time.Hour), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range w.h.routes() {
		if r.access == forAnyone {
			continue
		}
		method, path, _ := strings.Cut(r.pattern, " ")
		wantError(t, w.call(method, path, "{}", ""), http.StatusUnauthorized, "unauthorized")
		for name, token := range map[string]string{
			"the private API's": private.Signed, "another key": otherKey.Signed, "expired": expired.Signed, "garbage": "x",
		} {
			rec := w.call(method, path, "{}", token)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s with a token that is %s: status %d, want 401", r.pattern, name, rec.Code)
			}
		}
		if r.access == forStaff {
			wantError(t, w.call(method, path, "{}", w.token(t, "user-1")), http.StatusForbidden, "staff_only")
		}
		// A browser's cookie signs nobody in here.
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.AddCookie(&http.Cookie{Name: "__Host-gembo_session", Value: w.token(t, "staff-1")})
		rec := httptest.NewRecorder()
		w.h.ServeHTTP(rec, req)
		wantError(t, rec, http.StatusUnauthorized, "unauthorized")
	}
	if h, _ := w.halts.CurrentHalt(context.Background()); h != nil || w.halts.Told() != 0 {
		t.Fatalf("a refused request changed the halt: %+v", h)
	}
	if w.market.flushes != 0 {
		t.Fatalf("a refused request deleted the market data %d times", w.market.flushes)
	}
}

// Issue #401: staff delete the market data, and what fails is not said to be
// done.
func TestStaffFlushTheMarketData(t *testing.T) {
	w := newWorld(t)
	if got := decode[FlushReply](t, w.staff(t, "DELETE", "/v1/flush", ""), http.StatusOK); got.DeletedKeys != 17 || w.market.flushes != 1 {
		t.Errorf("reply = %+v after %d flushes", got, w.market.flushes)
	}
	w.market.err = errors.New("redis is down: secret detail")
	rec := w.staff(t, "DELETE", "/v1/flush", "")
	wantError(t, rec, http.StatusInternalServerError, "internal")
	if strings.Contains(rec.Body.String(), "secret detail") {
		t.Errorf("the error was served: %s", rec.Body)
	}
}

// The staff right and the account are read on each request, and what cannot be
// read lets nothing through.
func TestTheRightIsReadOnEachRequest(t *testing.T) {
	w := newWorld(t)
	token := w.token(t, "staff-1")
	get := func() *httptest.ResponseRecorder { return w.call("GET", "/v1/account", "", token) }
	if got := decode[accountView](t, get(), http.StatusOK); got.Email != "staff@example.test" {
		t.Errorf("account = %+v", got)
	}

	w.users.byID["staff-1"].IsStaff = false
	wantError(t, get(), http.StatusForbidden, "staff_only")
	// Ending one's own token is not refused with the right gone.
	decode[logoutResponse](t, w.call("POST", "/v1/auth/logout", "", w.token(t, "staff-1")), http.StatusOK)
	w.users.byID["staff-1"].IsStaff = true

	w.users.err = errors.New("database is down")
	wantError(t, get(), http.StatusServiceUnavailable, "auth_unavailable")
	w.users.err = nil
	w.deny.err = errors.New("redis is down")
	wantError(t, get(), http.StatusServiceUnavailable, "auth_unavailable")
	w.deny.err = nil

	delete(w.users.byID, "staff-1")
	wantError(t, get(), http.StatusUnauthorized, "unauthorized")
}

func TestLogin(t *testing.T) {
	w := newWorld(t)
	login := func(email, pass string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(loginRequest{Email: email, Password: pass})
		return w.call("POST", "/v1/auth/login", string(body), "")
	}
	wantError(t, login("staff@example.test", "wrong"), http.StatusUnauthorized, "invalid_credentials")
	wantError(t, login("nobody@example.test", password), http.StatusUnauthorized, "invalid_credentials")
	wantError(t, login("user@example.test", password), http.StatusForbidden, "staff_only")
	wantError(t, login("user@example.test", "wrong"), http.StatusUnauthorized, "invalid_credentials")
	wantError(t, w.call("POST", "/v1/auth/login", "not json", ""), http.StatusBadRequest, "invalid_body")

	rec := login("staff@example.test", password)
	token := decode[loginResponse](t, rec, http.StatusOK).Token
	if len(rec.Result().Cookies()) != 0 {
		t.Error("the admin API set a cookie")
	}
	// It is a token of this API and of no other.
	if _, err := apitoken.Parse(secret, apitoken.AdminAudience, token); err != nil {
		t.Errorf("the admin API refuses its own token: %v", err)
	}
	if _, err := apitoken.Parse(secret, "", token); err == nil {
		t.Error("the private API would take an admin token")
	}

	decode[logoutResponse](t, w.call("POST", "/v1/auth/logout", "", token), http.StatusOK)
	wantError(t, w.call("GET", "/v1/account", "", token), http.StatusUnauthorized, "unauthorized")

	other := w.token(t, "staff-1")
	decode[logoutResponse](t, w.staff(t, "POST", "/v1/auth/logout-all", ""), http.StatusOK)
	wantError(t, w.call("GET", "/v1/account", "", other), http.StatusUnauthorized, "unauthorized")
}

func TestHaltChangeAndResume(t *testing.T) {
	w := newWorld(t)
	w.halts.Waiting = domain.WaitingOpens{Trades: 3, Entries: 2}

	idle := decode[HaltStatus](t, w.staff(t, "GET", "/v1/order-guard/halt", ""), http.StatusOK)
	if idle.Halted || idle.Halt != nil || idle.Waiting != (WaitingView{Trades: 3, Entries: 2}) ||
		idle.SuggestedMessages[domain.HaltMaintenance] == "" || idle.SuggestedMessages[domain.HaltIncident] == "" {
		t.Errorf("status = %+v", idle)
	}
	wantError(t, w.staff(t, "PATCH", "/v1/order-guard/halt", `{"message":"x"}`), http.StatusConflict, "not_halted")

	// A halt with nothing said is an incident with the suggested message.
	first := decode[HaltReply](t, w.staff(t, "POST", "/v1/order-guard/halt", ""), http.StatusOK)
	if !first.Started || !first.Halted || first.Halt.Kind != domain.HaltIncident || first.Halt.Source != domain.HaltByStaff ||
		first.Halt.Message != domain.HaltIncident.SuggestedMessage() || first.Halt.StartedBy != "staff@example.test" {
		t.Fatalf("halt = %+v %+v", first, first.Halt)
	}
	again := decode[HaltReply](t, w.staff(t, "POST", "/v1/order-guard/halt", `{"kind":"maintenance","message":"Other"}`), http.StatusOK)
	if again.Started || again.Halt.Message != first.Halt.Message || w.halts.Told() != 1 {
		t.Errorf("halting twice: %+v, told %d times", again.Halt, w.halts.Told())
	}

	back := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	changed := decode[HaltStatus](t, w.staff(t, "PATCH", "/v1/order-guard/halt",
		`{"message":" Still on it. ","note":"venue down","expected_back":"`+back.Format(time.RFC3339)+`"}`), http.StatusOK)
	if changed.Halt.Message != "Still on it." || changed.Halt.Note != "venue down" ||
		changed.Halt.ExpectedBack == nil || !changed.Halt.ExpectedBack.Equal(back) || w.halts.Told() != 1 {
		t.Errorf("changed = %+v, told %d times", changed.Halt, w.halts.Told())
	}
	changed = decode[HaltStatus](t, w.staff(t, "PATCH", "/v1/order-guard/halt", `{"expected_back":"","notify":true}`), http.StatusOK)
	if changed.Halt.ExpectedBack != nil || w.halts.Told() != 2 || changed.Halt.Message != "Still on it." {
		t.Errorf("changed = %+v, told %d times", changed.Halt, w.halts.Told())
	}

	resumed := decode[ResumeReply](t, w.staff(t, "POST", "/v1/order-guard/resume", ""), http.StatusOK)
	if !resumed.Resumed || resumed.Halted || resumed.Ended == nil || resumed.Ended.EndedBy != "staff@example.test" {
		t.Errorf("resume = %+v %+v", resumed, resumed.Ended)
	}
	resumed = decode[ResumeReply](t, w.staff(t, "POST", "/v1/order-guard/resume", ""), http.StatusOK)
	if resumed.Resumed || resumed.Ended != nil || w.halts.Told() != 3 {
		t.Errorf("resume of nothing = %+v, told %d times", resumed, w.halts.Told())
	}

	halts := decode[[]domain.PlatformHalt](t, w.staff(t, "GET", "/v1/order-guard/halts?limit=5", ""), http.StatusOK)
	if len(halts) != 1 || halts[0].EndedAt == nil || halts[0].Note != "venue down" {
		t.Errorf("history = %+v", halts)
	}
}

func TestAHaltRequestIsChecked(t *testing.T) {
	w := newWorld(t)
	long := strings.Repeat("a", domain.MaxHaltMessage+1)
	for body, code := range map[string]string{
		`{"kind":"holiday"}`:         "invalid_kind",
		`{"message":"` + long + `"}`: "message_too_long",
		`{"note":"` + strings.Repeat("a", domain.MaxHaltNote+1) + `"}`: "note_too_long",
		`{"expected_back":"2001-01-01T00:00:00Z"}`:                     "invalid_expected_back",
		`{"expected_back":"soon"}`:                                     "invalid_body",
		`[`:                                                            "invalid_body",
	} {
		wantError(t, w.staff(t, "POST", "/v1/order-guard/halt", body), http.StatusBadRequest, code)
	}
	if h, _ := w.halts.CurrentHalt(context.Background()); h != nil {
		t.Fatalf("a refused halt halted: %+v", h)
	}
	decode[HaltReply](t, w.staff(t, "POST", "/v1/order-guard/halt", ""), http.StatusOK)
	for body, code := range map[string]string{
		`{}`: "nothing_to_change", `{"notify":false}`: "nothing_to_change", "": "invalid_body",
		`{"expected_back":"soon"}`:   "invalid_expected_back",
		`{"message":"` + long + `"}`: "message_too_long",
	} {
		wantError(t, w.staff(t, "PATCH", "/v1/order-guard/halt", body), http.StatusBadRequest, code)
	}
	wantError(t, w.staff(t, "GET", "/v1/order-guard/halts?limit=0", ""), http.StatusBadRequest, "invalid_limit")
}

func TestAStoreThatFailsIsNotReportedAsDone(t *testing.T) {
	w := newWorld(t)
	w.halts.Err = errors.New("database is down: secret detail")
	w.guard.err = w.halts.Err
	for _, r := range []struct{ method, path, body string }{
		{"GET", "/v1/order-guard/halt", ""},
		{"POST", "/v1/order-guard/halt", ""},
		{"PATCH", "/v1/order-guard/halt", `{"message":"x"}`},
		{"POST", "/v1/order-guard/resume", ""},
		{"GET", "/v1/order-guard/halts", ""},
		{"GET", "/v1/order-guard", ""},
	} {
		rec := w.staff(t, r.method, r.path, r.body)
		wantError(t, rec, http.StatusInternalServerError, "internal")
		if strings.Contains(rec.Body.String(), "secret detail") {
			t.Errorf("%s %s served the error: %s", r.method, r.path, rec.Body)
		}
	}
}

func TestHealth(t *testing.T) {
	w := newWorld(t)
	got := decode[HealthView](t, w.call("GET", "/v1/health", "", ""), http.StatusOK)
	if got.Status != "ok" || got.API != "admin" || got.Environment != "ci" {
		t.Errorf("health = %+v", got)
	}
}

func TestNewNeedsEverything(t *testing.T) {
	w := newWorld(t)
	totals := w.guard.totals()
	noPrices := totals
	noPrices.Prices = nil
	for name, err := range map[string]error{
		"no users":       second(New(nil, w.halts, totals, w.deny, w.market, WithJWTSecret(secret))),
		"no halts":       second(New(w.users, nil, totals, w.deny, w.market, WithJWTSecret(secret))),
		"no totals":      second(New(w.users, w.halts, Totals{}, w.deny, w.market, WithJWTSecret(secret))),
		"no prices":      second(New(w.users, w.halts, noPrices, w.deny, w.market, WithJWTSecret(secret))),
		"no list":        second(New(w.users, w.halts, totals, nil, w.market, WithJWTSecret(secret))),
		"no market data": second(New(w.users, w.halts, totals, w.deny, nil, WithJWTSecret(secret))),
		"no secret":      second(New(w.users, w.halts, totals, w.deny, w.market)),
		"no ttl":         second(New(w.users, w.halts, totals, w.deny, w.market, WithJWTSecret(secret), WithTokenTTL(0))),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func second[T any](_ T, err error) error { return err }
