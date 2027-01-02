package api

// Login issues a token with an id, logout ends that one token, and every
// authenticated route refuses an ended token (issue #112).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/apitoken"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	authTestEmail    = "operator@example.test"
	authTestPassword = "correct horse battery staple"
)

// authFixture is the real handler, with the real login, token check and logout,
// over fakes of its stores.
type authFixture struct {
	h     *Handler
	guard *fakeGuardStore
	deny  *fakeDenylist
	users *mockUserStore
	spy   *spyUsers
	// positions holds the one position these tests try to write: pendingRoute
	// deletes it, which a browser session may do with the order switch off.
	positions *mockPositionStore
}

// pendingRoute deletes the operator's pending position "x", the name routesOf
// puts for a route's parameter.
const pendingRoute = "/v1/positions/x"

// holdPending puts the position pendingRoute deletes there, or back.
func (f *authFixture) holdPending() {
	f.positions.mu.Lock()
	defer f.positions.mu.Unlock()
	f.positions.positions["x"] = &domain.Position{ID: "x", UserID: "operator-1", Symbol: sizedBTC, Status: domain.PositionStatusPending}
}

// deleted says whether the write these tests try ran.
func (f *authFixture) deleted() bool {
	f.positions.mu.Lock()
	defer f.positions.mu.Unlock()
	_, held := f.positions.positions["x"]
	return !held
}

// spyUsers counts the lookups of a user by id, which is what requireAuth makes,
// and can fail them. Everything else goes to the store it wraps.
type spyUsers struct {
	store.UserStore
	mu   sync.Mutex
	gets int
	err  error
}

func (s *spyUsers) GetUserByID(ctx context.Context, id string) (*domain.User, error) {
	s.mu.Lock()
	s.gets++
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.UserStore.GetUserByID(ctx, id)
}

func (s *spyUsers) lookups() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	hash, err := bcrypt.GenerateFromPassword([]byte(authTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	users, ok := h.userStore.(*mockUserStore)
	if !ok {
		t.Fatalf("user store is %T, want *mockUserStore", h.userStore)
	}
	u := &domain.User{ID: "operator-1", Email: authTestEmail, PasswordHash: string(hash)}
	users.usersByID[u.ID], users.usersByEmail[u.Email] = u, u
	deny, ok := h.denylist.(*fakeDenylist)
	if !ok {
		t.Fatalf("denylist is %T, want *fakeDenylist", h.denylist)
	}
	spy := &spyUsers{UserStore: users}
	h.userStore = spy
	f := &authFixture{h: h, guard: gs, deny: deny, users: users, spy: spy, positions: ps}
	f.holdPending()
	return f
}

// do sends a request with the token, or none when token is empty.
func (f *authFixture) do(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

// login signs in as the operator and returns the token the API issued.
func (f *authFixture) login(t *testing.T) string {
	t.Helper()
	rec := f.do(http.MethodPost, "/v1/auth/login", "",
		`{"email":"`+authTestEmail+`","password":"`+authTestPassword+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data loginResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Data.Token == "" {
		t.Fatalf("login: reply %q holds no token (%v)", rec.Body.String(), err)
	}
	return body.Data.Token
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error == nil {
		t.Fatalf("status %d: reply %q is not an error envelope (%v)", rec.Code, rec.Body.String(), err)
	}
	return body.Error.Code
}

func tokenClaims(t *testing.T, token string) jwt.MapClaims {
	t.Helper()
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		t.Fatalf("parse token: %v", err)
	}
	return claims
}

func TestLoginIssuesATokenWithAnIDAndEveryLoginANewOne(t *testing.T) {
	f := newAuthFixture(t)
	first, second := f.login(t), f.login(t)

	c1, c2 := tokenClaims(t, first), tokenClaims(t, second)
	id1, _ := c1["jti"].(string)
	id2, _ := c2["jti"].(string)
	if len(id1) < 32 || len(id2) < 32 {
		t.Fatalf("token ids %q and %q: want at least 128 bits each", id1, id2)
	}
	if id1 == id2 {
		t.Fatalf("two logins share the token id %q: ending one would end both", id1)
	}
	for _, c := range []jwt.MapClaims{c1, c2} {
		if c["sub"] != "operator-1" || c["exp"] == nil || c["iat"] == nil {
			t.Errorf("claims = %v, want sub, exp and iat", c)
		}
	}
	// Both work, and the check that they work reads the list once each.
	for _, tok := range []string{first, second} {
		if rec := f.do(http.MethodGet, "/v1/account", tok, ""); rec.Code != http.StatusOK {
			t.Errorf("GET /v1/account with a fresh token: status = %d: %s", rec.Code, rec.Body.String())
		}
	}
}

// A protected route is any route the handler serves that is not marked public.
// The routes are read from its table (Handler.routes), so that one added without
// auth, or one that skips the check for ended tokens, fails here and not in a
// review.
var pathParamRE = regexp.MustCompile(`\{[^}]*\}`)

type routeRequest struct{ method, path string }

func routesOf(h *Handler) (protected, public []routeRequest) {
	for _, r := range h.routes() {
		method, path, ok := strings.Cut(r.pattern, " ")
		if !ok { // a pattern with no method
			method, path = http.MethodGet, r.pattern
		}
		path = pathParamRE.ReplaceAllString(path, "x")
		if r.public {
			public = append(public, routeRequest{method, path})
		} else {
			protected = append(protected, routeRequest{method, path})
		}
	}
	return protected, public
}

// assertEveryAuthenticatedRouteRefuses sends the token to every protected route
// and wants 401 from each, with the message the API gives for that reason. The
// routes are the ones the handler serves (see routesOf), so one added without
// auth, or one that skips a check, fails here. A write route that ran would show
// in the pending position, which one of them deletes.
func assertEveryAuthenticatedRouteRefuses(t *testing.T, f *authFixture, token, wantMessage string) {
	t.Helper()
	protected, public := routesOf(f.h)

	wantPublic := map[string]bool{"GET /v1/health": true, "POST /v1/auth/login": true, "POST /v1/auth/session": true}
	for _, r := range public {
		if !wantPublic[r.method+" "+r.path] {
			t.Errorf("%s %s is registered without auth: if it is meant to be public, say so here", r.method, r.path)
		}
	}

	for _, r := range protected {
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			rec := f.do(r.method, r.path, token, `{"reason":"must not happen"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != "unauthorized" {
				t.Errorf("error code = %q, want unauthorized", code)
			}
			if !strings.Contains(rec.Body.String(), wantMessage) {
				t.Errorf("reply %q does not say %q", rec.Body.String(), wantMessage)
			}
		})
	}
	if f.deleted() {
		t.Error("a refused token deleted a position")
	}

	// Public routes do not look at the token.
	if rec := f.do(http.MethodGet, "/v1/health", token, ""); rec.Code != http.StatusOK {
		t.Errorf("GET /v1/health with a refused token: status = %d", rec.Code)
	}
}

func TestLogoutEndsTheTokenOnEveryAuthenticatedRoute(t *testing.T) {
	f := newAuthFixture(t)

	token := f.login(t)
	// Before: the token is accepted on a read and on a write route.
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/positions before logout: status = %d: %s", rec.Code, rec.Body.String())
	}

	rec := f.do(http.MethodPost, "/v1/auth/logout", token, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked":true`) {
		t.Fatalf("logout: status = %d: %s", rec.Code, rec.Body.String())
	}

	assertEveryAuthenticatedRouteRefuses(t, f, token, "sign in again")
}

func TestLogoutEndsOnlyTheTokenItWasGiven(t *testing.T) {
	f := newAuthFixture(t)
	laptop, ci := f.login(t), f.login(t)

	if rec := f.do(http.MethodPost, "/v1/auth/logout", laptop, ""); rec.Code != http.StatusOK {
		t.Fatalf("logout: status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodGet, "/v1/positions", laptop, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("the token that logged out: status = %d, want 401", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/v1/positions", ci, ""); rec.Code != http.StatusOK {
		t.Errorf("the user's other token: status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// What the issue pinned: a token issued after a logout is accepted, also one
// issued in the same second, because a token is ended by its id and not by the
// time it was issued.
func TestATokenIssuedAfterALogoutIsAccepted(t *testing.T) {
	f := newAuthFixture(t)
	old := f.login(t)
	f.do(http.MethodPost, "/v1/auth/logout", old, "")
	fresh := f.login(t)

	if rec := f.do(http.MethodGet, "/v1/positions", fresh, ""); rec.Code != http.StatusOK {
		t.Errorf("a token issued after the logout: status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodGet, "/v1/positions", old, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("the token that logged out: status = %d, want 401", rec.Code)
	}
}

func TestLogoutTwiceIsRefusedTheSecondTime(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	if rec := f.do(http.MethodPost, "/v1/auth/logout", token, ""); rec.Code != http.StatusOK {
		t.Fatalf("first logout: status = %d", rec.Code)
	}
	// The token is already ended, so the check refuses it before logout runs. A
	// client treats that 401 as "already ended".
	if rec := f.do(http.MethodPost, "/v1/auth/logout", token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("second logout: status = %d, want 401", rec.Code)
	}
}

func TestLogoutNeedsAToken(t *testing.T) {
	f := newAuthFixture(t)
	if rec := f.do(http.MethodPost, "/v1/auth/logout", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("logout with no token: status = %d, want 401", rec.Code)
	}
	if len(f.deny.revoked) != 0 {
		t.Errorf("denylist = %v, want empty", f.deny.revoked)
	}
}

// The entry is kept until the token would have expired, so the list holds a
// logged-out token for exactly as long as that token could be used.
func TestLogoutKeepsTheEntryUntilTheTokenExpires(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	claims := tokenClaims(t, token)
	f.do(http.MethodPost, "/v1/auth/logout", token, "")

	id, _ := claims["jti"].(string)
	got, ok := f.deny.revoked[id]
	if !ok {
		t.Fatalf("denylist = %v, want an entry for %q", f.deny.revoked, id)
	}
	if want := time.Unix(int64(claims["exp"].(float64)), 0); !got.Equal(want) {
		t.Errorf("entry expires at %v, want the token's expiry %v", got, want)
	}
	if strings.Contains(strings.Join(keysOf(f.deny.revoked), " "), token) {
		t.Error("the denylist holds the token itself, not only its id")
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestATokenWithNoIDIsRefused(t *testing.T) {
	f := newAuthFixture(t)
	// What an API before #112 issued: signed with the right key and not expired,
	// and with nothing to end it by.
	old := tokenWithClaims(testJWTSecret, jwt.MapClaims{"jti": nil, "sub": "operator-1"})
	rec := f.do(http.MethodGet, "/v1/positions", old, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a token with no id: status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sign in again") {
		t.Errorf("reply %q does not say to sign in again", rec.Body.String())
	}
	if f.deny.readCount() != 0 {
		t.Error("the list was read for a token that has no id")
	}

	empty := tokenWithClaims(testJWTSecret, jwt.MapClaims{"jti": ""})
	if rec := f.do(http.MethodGet, "/v1/positions", empty, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("a token with an empty id: status = %d, want 401", rec.Code)
	}
	number := tokenWithClaims(testJWTSecret, jwt.MapClaims{"jti": 12345})
	if rec := f.do(http.MethodGet, "/v1/positions", number, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("a token whose id is not a string: status = %d, want 401", rec.Code)
	}
}

// With no expiry the entry that ends the token could never be dropped.
func TestATokenWithNoExpiryIsRefused(t *testing.T) {
	f := newAuthFixture(t)
	forever := tokenWithClaims(testJWTSecret, jwt.MapClaims{"exp": nil})
	if rec := f.do(http.MethodGet, "/v1/positions", forever, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("a token with no expiry: status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
}

func TestAnExpiredTokenIsStillRefused(t *testing.T) {
	f := newAuthFixture(t)
	past := tokenWithClaims(testJWTSecret, jwt.MapClaims{"exp": time.Now().Add(-time.Minute).Unix()})
	if rec := f.do(http.MethodGet, "/v1/positions", past, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("an expired token: status = %d, want 401", rec.Code)
	}
}

// An outage is not a reason to accept a token that may have been ended, and it
// is not a reason to tell the operator to sign in again either: 503, not 401.
func TestWhenTheDenylistCannotBeReadNoTokenIsAccepted(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.deny.readErr = errors.New("dial tcp 10.0.0.5:6379: connection refused")

	for _, r := range []routeRequest{
		{http.MethodGet, "/v1/positions"},
		{http.MethodDelete, pendingRoute},
		{http.MethodGet, "/v1/account"},
	} {
		rec := f.do(r.method, r.path, token, "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status = %d, want 503: %s", r.method, r.path, rec.Code, rec.Body.String())
			continue
		}
		if code := errorCode(t, rec); code != "auth_unavailable" {
			t.Errorf("%s %s: error code = %q, want auth_unavailable", r.method, r.path, code)
		}
		if strings.Contains(rec.Body.String(), "10.0.0.5") {
			t.Errorf("%s %s: the reply leaks the store's address: %s", r.method, r.path, rec.Body.String())
		}
	}
	if f.deleted() {
		t.Error("the deletion ran while the token could not be checked")
	}

	// Back up, the same token works: nothing was recorded against it.
	f.deny.readErr = nil
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusOK {
		t.Errorf("after the outage: status = %d, want 200", rec.Code)
	}
}

// A handler wired without a list is a mistake, and it must not mean "no token
// is ever ended".
func TestAHandlerWithoutADenylistAcceptsNoToken(t *testing.T) {
	h := NewHandler(base.NewRegistry(), &mockStore{}, WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour))
	req := httptest.NewRequest(http.MethodGet, "/v1/exchanges", nil)
	req.Header.Set("Authorization", "Bearer "+testToken())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

// If the entry cannot be written the token is still valid, and the reply must
// not say it was ended.
func TestLogoutThatCannotRecordTheEntryIsRefusedAndTheTokenStaysValid(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.deny.writeErr = errors.New("redis: connection pool timeout")

	rec := f.do(http.MethodPost, "/v1/auth/logout", token, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("logout: status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "auth_unavailable" {
		t.Errorf("error code = %q, want auth_unavailable", code)
	}
	if !strings.Contains(rec.Body.String(), "stays valid") {
		t.Errorf("reply %q does not say the token stays valid", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "pool timeout") {
		t.Errorf("reply leaks the store's error: %s", rec.Body.String())
	}
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusOK {
		t.Errorf("the token after a failed logout: status = %d, want 200", rec.Code)
	}
}

// Latency (operating constraint 6 in AGENTS.md): the check is one read of the list per
// authenticated request, and logging in and the public routes make none.
func TestTheDenylistIsReadOncePerAuthenticatedRequest(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.do(http.MethodGet, "/v1/health", "", "")
	f.do(http.MethodGet, "/v1/health", token, "")
	if n := f.deny.readCount(); n != 0 {
		t.Fatalf("login and a public route read the list %d times, want 0", n)
	}
	for i := 1; i <= 3; i++ {
		f.do(http.MethodGet, "/v1/positions", token, "")
		if n := f.deny.readCount(); n != i {
			t.Fatalf("after %d authenticated requests the list was read %d times, want %d", i, n, i)
		}
	}
}

// The user lookup (issue #112, approach A): a token goes on being valid for the
// signature, the expiry and the denylist, and is refused once its user is gone.

func TestADeletedUsersTokenIsRefusedOnEveryAuthenticatedRoute(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)

	// Before: accepted on a read and on a write route.
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/positions before the deletion: status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodDelete, pendingRoute, token, ""); rec.Code != http.StatusNoContent || !f.deleted() {
		t.Fatalf("a write before the deletion: status = %d: %s", rec.Code, rec.Body.String())
	}
	f.holdPending()

	delete(f.users.usersByID, "operator-1")
	delete(f.users.usersByEmail, authTestEmail)

	// After: nothing runs, and the reply is the one the account route always gave.
	assertEveryAuthenticatedRouteRefuses(t, f, token, "account no longer exists")
}

// Logging out is a request like any other: a deleted user's token cannot end
// itself, and writes nothing to the list.
func TestADeletedUsersTokenCannotLogOut(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	delete(f.users.usersByID, "operator-1")

	if rec := f.do(http.MethodPost, "/v1/auth/logout", token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("logout of a deleted user's token: status = %d, want 401", rec.Code)
	}
	if len(f.deny.revoked) != 0 {
		t.Errorf("denylist = %v, want empty", f.deny.revoked)
	}
}

func TestDeletingOneUserLeavesTheTokensOfAnotherAlone(t *testing.T) {
	f := newAuthFixture(t)
	other := &domain.User{ID: "operator-2", Email: "second@example.test"}
	f.users.usersByID[other.ID] = other
	otherToken := tokenWithClaims(testJWTSecret, jwt.MapClaims{"sub": other.ID})
	token := f.login(t)

	delete(f.users.usersByID, "operator-1")
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("the deleted user's token: status = %d, want 401", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/v1/positions", otherToken, ""); rec.Code != http.StatusOK {
		t.Errorf("another user's token: status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// An outage of the database is not a reason to accept a token whose user may be
// gone, and not a reason to tell the operator to sign in again: 503, not 401.
func TestWhenTheUserCannotBeLookedUpNoTokenIsAccepted(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.spy.err = errors.New("get user by id: dial tcp 10.0.0.9:5432: i/o timeout")

	for _, r := range []routeRequest{
		{http.MethodGet, "/v1/positions"},
		{http.MethodDelete, pendingRoute},
		{http.MethodGet, "/v1/exchanges"},
	} {
		rec := f.do(r.method, r.path, token, "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status = %d, want 503: %s", r.method, r.path, rec.Code, rec.Body.String())
			continue
		}
		if code := errorCode(t, rec); code != "auth_unavailable" {
			t.Errorf("%s %s: error code = %q, want auth_unavailable", r.method, r.path, code)
		}
		if strings.Contains(rec.Body.String(), "10.0.0.9") {
			t.Errorf("%s %s: the reply leaks the database's address: %s", r.method, r.path, rec.Body.String())
		}
	}
	if f.deleted() {
		t.Error("the deletion ran while the user could not be looked up")
	}

	f.spy.err = nil
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusOK {
		t.Errorf("after the outage: status = %d, want 200", rec.Code)
	}
}

// Latency (operating constraint 6 in AGENTS.md): one lookup of the user per authenticated
// request, none for a public route, and none for a token the denylist already
// refuses, since that is answered without the database.
func TestTheUserIsLookedUpOncePerAuthenticatedRequest(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.do(http.MethodGet, "/v1/health", "", "")
	f.do(http.MethodGet, "/v1/health", token, "")
	if n := f.spy.lookups(); n != 0 {
		t.Fatalf("login and a public route looked a user up %d times by id, want 0", n)
	}
	for i := 1; i <= 3; i++ {
		f.do(http.MethodGet, "/v1/exchanges", token, "")
		if n := f.spy.lookups(); n != i {
			t.Fatalf("after %d authenticated requests the user was looked up %d times, want %d", i, n, i)
		}
	}

	f.do(http.MethodPost, "/v1/auth/logout", token, "") // one lookup of its own
	before := f.spy.lookups()
	f.do(http.MethodGet, "/v1/exchanges", token, "")
	if n := f.spy.lookups(); n != before {
		t.Errorf("a token the denylist refuses cost %d database reads, want 0", n-before)
	}
}

// A handler with no database has no accounts: its login says so, and the token
// checks that do not need one still run. This is how the public e2e runs the api.
func TestAHandlerWithNoUserStoreChecksNoUser(t *testing.T) {
	deny := newFakeDenylist()
	h := NewHandler(base.NewRegistry(), &mockStore{},
		WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour), WithTokenDenylist(deny))
	do := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/exchanges", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	token := testToken()
	if code := do(token); code != http.StatusOK {
		t.Errorf("a signed, unexpired token: status = %d, want 200", code)
	}
	if err := deny.Revoke(context.Background(), tokenClaims(t, token)["jti"].(string), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if code := do(token); code != http.StatusUnauthorized {
		t.Errorf("the same token once ended: status = %d, want 401", code)
	}
}

// Logout everywhere (issue #112, scope item 3): one request ends every token of
// the user, on every machine, and no one else's.

func TestLogoutEverywhereEndsEveryTokenOfTheUserOnEveryRoute(t *testing.T) {
	f := newAuthFixture(t)
	laptop, ci := f.login(t), f.login(t)
	for _, tok := range []string{laptop, ci} {
		if rec := f.do(http.MethodGet, "/v1/positions", tok, ""); rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/positions before: status = %d: %s", rec.Code, rec.Body.String())
		}
	}

	// Asked with one of them, and ended along with the rest.
	rec := f.do(http.MethodPost, "/v1/auth/logout-all", laptop, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked":true`) {
		t.Fatalf("logout-all: status = %d: %s", rec.Code, rec.Body.String())
	}

	for name, tok := range map[string]string{"the token that asked": laptop, "the token on another machine": ci} {
		t.Run(name, func(t *testing.T) {
			assertEveryAuthenticatedRouteRefuses(t, f, tok, "every token of this user was ended")
		})
	}
	if len(f.deny.revoked) != 0 {
		t.Errorf("logging out everywhere ended tokens one by one: %v", f.deny.revoked)
	}
}

func TestLogoutEverywhereLeavesOtherUsersAlone(t *testing.T) {
	f := newAuthFixture(t)
	other := &domain.User{ID: "operator-2", Email: "second@example.test"}
	f.users.usersByID[other.ID] = other
	otherToken := tokenWithClaims(testJWTSecret, jwt.MapClaims{"sub": other.ID})
	token := f.login(t)

	if rec := f.do(http.MethodPost, "/v1/auth/logout-all", token, ""); rec.Code != http.StatusOK {
		t.Fatalf("logout-all: status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("the user's token: status = %d, want 401", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/v1/positions", otherToken, ""); rec.Code != http.StatusOK {
		t.Errorf("another user's token: status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// What the issue asked to be pinned. A token states when it was issued in whole
// seconds, so one issued in the cutoff's own second cannot be told from one
// issued before it: it is refused, the safe side. One issued a second later is
// accepted.
func TestATokenIssuedInTheCutoffSecondIsRefusedAndOneASecondLaterIsNot(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.do(http.MethodPost, "/v1/auth/logout-all", token, "")
	cutoff := f.deny.cutoff("operator-1")
	if cutoff.IsZero() {
		t.Fatal("no cutoff was recorded for the user")
	}

	issuedAt := func(sec int64) string {
		return tokenWithClaims(testJWTSecret, jwt.MapClaims{"sub": "operator-1", "iat": sec})
	}
	for _, tc := range []struct {
		name string
		iat  int64
		want int
	}{
		{"a day before", cutoff.Unix() - 86400, http.StatusUnauthorized},
		{"the second before", cutoff.Unix() - 1, http.StatusUnauthorized},
		{"the cutoff's own second", cutoff.Unix(), http.StatusUnauthorized},
		{"the second after", cutoff.Unix() + 1, http.StatusOK},
		{"a day after", cutoff.Unix() + 86400, http.StatusOK},
	} {
		if rec := f.do(http.MethodGet, "/v1/positions", issuedAt(tc.iat), ""); rec.Code != tc.want {
			t.Errorf("a token issued %s: status = %d, want %d: %s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}

	// A real login a second later is accepted, which is what an operator does.
	time.Sleep(time.Until(cutoff.Add(time.Second)) + 20*time.Millisecond)
	fresh := f.login(t)
	if rec := f.do(http.MethodGet, "/v1/positions", fresh, ""); rec.Code != http.StatusOK {
		t.Errorf("a login a second after logging out everywhere: status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("the token from before: status = %d, want 401", rec.Code)
	}
}

// Without an issue time a token cannot be told from one issued after the cutoff.
func TestATokenWithNoIssueTimeIsRefused(t *testing.T) {
	f := newAuthFixture(t)
	tok := tokenWithClaims(testJWTSecret, jwt.MapClaims{"sub": "operator-1", "iat": nil})
	rec := f.do(http.MethodGet, "/v1/positions", tok, "")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "sign in again") {
		t.Fatalf("a token with no issue time: status = %d, want 401 saying to sign in again: %s", rec.Code, rec.Body.String())
	}
	if f.deny.readCount() != 0 {
		t.Error("the list was read for a token that has no issue time")
	}
}

func TestLogoutEverywhereKeepsTheCutoffForTheTokenLifetime(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.do(http.MethodPost, "/v1/auth/logout-all", token, "")
	if got := f.deny.keptFor["operator-1"]; got != f.h.tokenTTL || got <= 0 {
		t.Errorf("cutoff kept for %v, want the token lifetime %v", got, f.h.tokenTTL)
	}
}

// If the cutoff cannot be recorded every token is still valid, and the reply
// must not say they were ended.
func TestLogoutEverywhereThatCannotRecordTheCutoffIsRefusedAndTokensStayValid(t *testing.T) {
	f := newAuthFixture(t)
	token := f.login(t)
	f.deny.writeErr = errors.New("redis: connection pool timeout")

	rec := f.do(http.MethodPost, "/v1/auth/logout-all", token, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("logout-all: status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "auth_unavailable" {
		t.Errorf("error code = %q, want auth_unavailable", code)
	}
	if !strings.Contains(rec.Body.String(), "stay valid") {
		t.Errorf("reply %q does not say the tokens stay valid", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "pool timeout") {
		t.Errorf("reply leaks the store's error: %s", rec.Body.String())
	}
	if rec := f.do(http.MethodGet, "/v1/positions", token, ""); rec.Code != http.StatusOK {
		t.Errorf("the token after a failed logout-all: status = %d, want 200", rec.Code)
	}
	if !f.deny.cutoff("operator-1").IsZero() {
		t.Error("a cutoff was recorded though the write failed")
	}
}

func TestLogoutEverywhereNeedsATokenOfAUserWhoExists(t *testing.T) {
	f := newAuthFixture(t)
	if rec := f.do(http.MethodPost, "/v1/auth/logout-all", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("logout-all with no token: status = %d, want 401", rec.Code)
	}
	token := f.login(t)
	delete(f.users.usersByID, "operator-1")
	if rec := f.do(http.MethodPost, "/v1/auth/logout-all", token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("logout-all by a deleted user: status = %d, want 401", rec.Code)
	}
	if !f.deny.cutoff("operator-1").IsZero() {
		t.Error("a cutoff was recorded for a user who does not exist")
	}
}

// A token of the admin API is none of this API's, even when it is signed with
// the same key, which the startup checks refuse to configure (issue #398).
func TestATokenThatNamesAnotherAPIIsRefused(t *testing.T) {
	f := newAuthFixture(t)
	for name, aud := range map[string]any{
		"the admin API": apitoken.AdminAudience,
		"a list":        []string{apitoken.AdminAudience},
		"empty":         "",
	} {
		token := tokenWithClaims(testJWTSecret, jwt.MapClaims{"sub": "operator-1", "aud": aud})
		rec := f.do(http.MethodGet, "/v1/positions", token, "")
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "another API") {
			t.Errorf("a token whose audience is %s: status = %d: %s, want 401", name, rec.Code, rec.Body.String())
		}
	}
}
