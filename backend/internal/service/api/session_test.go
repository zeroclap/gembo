package api

// The browser's session (issue #275): signing in sets a cookie that no script
// can read, requireAuth takes the same token from it and judges it as it judges
// a bearer token, and a request that comes with it is held to its origin.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/config"
)

const (
	appOrigin   = "http://localhost:3000"
	otherOrigin = "https://attacker.example"
)

// sessionFixture is the auth fixture of a handler that was given the browser
// app's origin and an environment.
type sessionFixture struct{ *authFixture }

func newSessionFixture(t *testing.T) *sessionFixture {
	t.Helper()
	f := newAuthFixture(t)
	f.h.webOrigins = map[string]bool{appOrigin: true}
	f.h.environment = config.EnvDev
	return &sessionFixture{f}
}

// request sends a request the way a browser would: with the session cookie when
// there is one, and the origin when given.
func (f *sessionFixture) request(method, path, cookie, origin, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f *sessionFixture) signInRequest(origin, email, password string) *httptest.ResponseRecorder {
	return f.request(http.MethodPost, "/v1/auth/session", "", origin, `{"email":"`+email+`","password":"`+password+`"}`)
}

// signIn signs the operator in from the app and returns the value of the cookie
// the browser would keep.
func (f *sessionFixture) signIn(t *testing.T) string {
	t.Helper()
	rec := f.signInRequest(appOrigin, authTestEmail, authTestPassword)
	if rec.Code != http.StatusOK {
		t.Fatalf("sign in: status = %d: %s", rec.Code, rec.Body.String())
	}
	return sessionCookie(t, rec).Value
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatalf("status %d: no %s cookie is set (Set-Cookie: %q)", rec.Code, sessionCookieName, rec.Header().Values("Set-Cookie"))
	return nil
}

func setsNoSessionCookie(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("status %d: sets cookies %q, want none", rec.Code, got)
	}
}

// clearsTheSession wants the reply to tell the browser to drop its session.
func clearsTheSession(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	c := sessionCookie(t, rec)
	if c.Value != "" || c.MaxAge >= 0 {
		t.Errorf("cookie = %q with Max-Age %d, want it cleared (empty, Max-Age below 0)", c.Value, c.MaxAge)
	}
}

type sessionReply struct {
	Data  sessionView `json:"data"`
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
}

func readSession(t *testing.T, rec *httptest.ResponseRecorder) sessionView {
	t.Helper()
	var reply sessionReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || reply.Error != nil {
		t.Fatalf("status %d: reply %q is not a session (%v)", rec.Code, rec.Body.String(), err)
	}
	return reply.Data
}

func TestSigningInFromTheAppPutsTheTokenInACookieNoScriptCanReadAndNotInTheReply(t *testing.T) {
	f := newSessionFixture(t)
	before := time.Now()
	rec := f.signInRequest(appOrigin, authTestEmail, authTestPassword)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	c := sessionCookie(t, rec)
	if c.Name != "__Host-gembo_session" {
		t.Errorf("cookie name = %q: the __Host- prefix is what keeps another subdomain from setting it", c.Name)
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
		t.Errorf("cookie = %+v, want HttpOnly, Secure, SameSite=Strict, Path=/ and no Domain", c)
	}
	if want := int(time.Hour / time.Second); c.MaxAge < want-5 || c.MaxAge > want {
		t.Errorf("Max-Age = %d, want the token's hour (%d)", c.MaxAge, want)
	}
	if n := len(rec.Header().Values("Set-Cookie")); n != 1 {
		t.Errorf("%d cookies set, want one", n)
	}

	// The reply holds who, where and until when, and nothing a script could use
	// to sign a request in.
	if strings.Contains(rec.Body.String(), c.Value) || strings.Contains(rec.Body.String(), "token") {
		t.Errorf("the reply %q holds the token or names one", rec.Body.String())
	}
	view := readSession(t, rec)
	if view.User.Email != authTestEmail || view.User.ID != "operator-1" || view.Environment != config.EnvDev {
		t.Errorf("session = %+v", view)
	}
	if want := before.Add(time.Hour); view.ExpiresAt.Before(want.Add(-5*time.Second)) || view.ExpiresAt.After(want.Add(5*time.Second)) {
		t.Errorf("expires_at = %v, want about %v", view.ExpiresAt, want)
	}

	// The cookie holds the very token POST /v1/auth/login would have issued.
	claims := tokenClaims(t, c.Value)
	if claims["sub"] != "operator-1" || claims["jti"] == "" || claims["jti"] == nil || claims["iat"] == nil || claims["exp"] == nil {
		t.Errorf("claims = %v, want a token with an id, an issue time and an expiry", claims)
	}
}

func TestSigningInFromAnotherOriginOrFromNoneIsRefusedWhateverThePassword(t *testing.T) {
	f := newSessionFixture(t)
	for name, origin := range map[string]string{
		"another site":         otherOrigin,
		"no origin":            "",
		"a null origin":        "null",
		"the app on a port":    "http://localhost:3001",
		"the app on https":     "https://localhost:3000",
		"the app with a path":  appOrigin + "/",
		"a look-alike":         "http://localhost:3000.attacker.example",
		"the app, other case":  "HTTP://LOCALHOST:3000",
		"the app with a space": appOrigin + " ",
	} {
		t.Run(name, func(t *testing.T) {
			rec := f.signInRequest(origin, authTestEmail, authTestPassword)
			if rec.Code != http.StatusForbidden || errorCode(t, rec) != "origin_refused" {
				t.Errorf("status = %d: %s, want 403 origin_refused", rec.Code, rec.Body.String())
			}
			setsNoSessionCookie(t, rec)
		})
	}
}

func TestSigningInKeepsEveryCheckOfTheLogin(t *testing.T) {
	f := newSessionFixture(t)
	tests := []struct {
		name         string
		email, pass  string
		body         string
		status       int
		code         string
		userStoreOff bool
	}{
		{name: "a wrong password", email: authTestEmail, pass: "wrong", status: http.StatusUnauthorized, code: "invalid_credentials"},
		{name: "an unknown email", email: "nobody@example.test", pass: authTestPassword, status: http.StatusUnauthorized, code: "invalid_credentials"},
		{name: "no password", email: authTestEmail, pass: "", status: http.StatusBadRequest, code: "missing_fields"},
		{name: "a body that is not JSON", body: "email=a", status: http.StatusBadRequest, code: "invalid_body"},
		{name: "no user store", email: authTestEmail, pass: authTestPassword, status: http.StatusServiceUnavailable, code: "auth_unavailable", userStoreOff: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.userStoreOff {
				store := f.h.userStore
				f.h.userStore = nil
				t.Cleanup(func() { f.h.userStore = store })
			}
			var rec *httptest.ResponseRecorder
			if tt.body != "" {
				rec = f.request(http.MethodPost, "/v1/auth/session", "", appOrigin, tt.body)
			} else {
				rec = f.signInRequest(appOrigin, tt.email, tt.pass)
			}
			if rec.Code != tt.status || errorCode(t, rec) != tt.code {
				t.Errorf("status = %d: %s, want %d %s", rec.Code, rec.Body.String(), tt.status, tt.code)
			}
			setsNoSessionCookie(t, rec)
		})
	}
}

// With no origin given there is no browser app: the API issues no session, and
// takes none from a request, even one that holds a perfectly good token.
func TestWithoutWebOriginsThereAreNoSessions(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	f.h.webOrigins = nil

	rec := f.signInRequest(appOrigin, authTestEmail, authTestPassword)
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "sessions_unavailable" {
		t.Errorf("sign in: status = %d: %s, want 503 sessions_unavailable", rec.Code, rec.Body.String())
	}
	setsNoSessionCookie(t, rec)

	rec = f.request(http.MethodGet, "/v1/auth/session", cookie, "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("a cookie with no origins configured: status = %d, want 401", rec.Code)
	}
	setsNoSessionCookie(t, rec) // a cookie it never issued is not its to clear
}

func TestTheCookieSignsAReadIn(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)

	// The page's own origin sends none on a read, or its own.
	for _, origin := range []string{"", appOrigin} {
		rec := f.request(http.MethodGet, "/v1/auth/session", cookie, origin, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("origin %q: status = %d: %s", origin, rec.Code, rec.Body.String())
		}
		view := readSession(t, rec)
		if view.User.Email != authTestEmail || view.Environment != config.EnvDev {
			t.Errorf("origin %q: session = %+v", origin, view)
		}
		setsNoSessionCookie(t, rec)
	}
	if rec := f.request(http.MethodGet, "/v1/auth/session", "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no cookie and no token: status = %d, want 401", rec.Code)
	}
}

// The session says who the account is now, and not what the token said when it
// was issued.
func TestTheSessionNamesTheAccountAsItIsNow(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	f.users.usersByID["operator-1"].Email = "renamed@example.test"

	rec := f.request(http.MethodGet, "/v1/auth/session", cookie, "", "")
	if got := readSession(t, rec).User.Email; got != "renamed@example.test" {
		t.Errorf("email = %q, want the account's current one", got)
	}
}

func TestTheBearerTokenOfLoginStillSignsInAndSeesTheSession(t *testing.T) {
	f := newSessionFixture(t)
	token := f.login(t)
	rec := f.do(http.MethodGet, "/v1/auth/session", token, "")
	if rec.Code != http.StatusOK || readSession(t, rec).Environment != config.EnvDev {
		t.Errorf("status = %d: %s", rec.Code, rec.Body.String())
	}
}

// A cookie is sent by the browser whoever asked it to, so a session may write
// only for the app, and may not be used to open the feed from another origin.
// Every route is tried: one registered later is held to the same.
func TestASessionIsHeldToTheOriginOnEveryRoute(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	protected, _ := routesOf(f.h)

	for _, r := range protected {
		write := !isSafeMethod(r.method)
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			// Another origin: refused, on any method.
			rec := f.request(r.method, r.path, cookie, otherOrigin, `{"reason":"must not happen"}`)
			if rec.Code != http.StatusForbidden || errorCode(t, rec) != "origin_refused" {
				t.Errorf("from another origin: status = %d: %s, want 403 origin_refused", rec.Code, rec.Body.String())
			}
			setsNoSessionCookie(t, rec)

			// A write that states no origin: refused.
			if write {
				rec := f.request(r.method, r.path, cookie, "", `{"reason":"must not happen"}`)
				if rec.Code != http.StatusForbidden || errorCode(t, rec) != "origin_refused" {
					t.Errorf("a write with no origin: status = %d: %s, want 403 origin_refused", rec.Code, rec.Body.String())
				}
			}

			if f.deleted() {
				t.Error("a refused request deleted a position")
			}

			// A bearer token carries no ambient authority: no page can make a
			// browser add one, so its origin is not what decides.
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(`{"reason":"must not happen"}`))
			req.Header.Set("Authorization", "Bearer "+f.login(t))
			req.Header.Set("Origin", otherOrigin)
			bearer := httptest.NewRecorder()
			f.h.ServeHTTP(bearer, req)
			if bearer.Code == http.StatusForbidden && strings.Contains(bearer.Body.String(), "origin_refused") {
				t.Errorf("a bearer token was held to an origin: %s", bearer.Body.String())
			}
			// That request may run: it does unless its token was issued in the
			// second of a logout everywhere. The position it may have deleted is
			// put back for the routes after this one.
			f.holdPending()
		})
	}
}

func TestTheAppMayWriteWithTheSession(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	rec := f.request(http.MethodDelete, pendingRoute, cookie, appOrigin, "")
	if rec.Code != http.StatusNoContent || !f.deleted() {
		t.Errorf("a write from the app: status = %d: %s", rec.Code, rec.Body.String())
	}
}

// An Authorization header decides: a wrong one is not replaced by a good cookie,
// and the cookie is not touched by it.
func TestABearerHeaderIsJudgedAloneAndNeverFallsBackToTheCookie(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/auth/session", nil)
	req.Header.Set("Authorization", "Bearer not-a-token")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	setsNoSessionCookie(t, rec)

	req = httptest.NewRequest(http.MethodGet, "/v1/auth/session", nil)
	req.Header.Set("Authorization", "Basic abc")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	rec = httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Bearer scheme") {
		t.Errorf("a header of another scheme: status = %d: %s, want 401 naming the scheme", rec.Code, rec.Body.String())
	}
}

// Whatever ends a token ends the session that carries it, on every route, and
// the browser is told to drop the cookie. This is the same check as for a bearer
// token (TestLogoutEndsTheTokenOnEveryAuthenticatedRoute and the tests beside
// it): the denylist, the logout-everywhere cutoff and the user's removal.
func TestEverythingThatEndsATokenEndsTheSessionOnEveryRoute(t *testing.T) {
	ends := []struct {
		name string
		end  func(t *testing.T, f *sessionFixture, cookie string)
		want string
	}{
		{"logout from the browser", func(t *testing.T, f *sessionFixture, cookie string) {
			rec := f.request(http.MethodPost, "/v1/auth/logout", cookie, appOrigin, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("logout: status = %d: %s", rec.Code, rec.Body.String())
			}
			clearsTheSession(t, rec)
		}, "token was ended"},
		{"logout everywhere from the browser", func(t *testing.T, f *sessionFixture, cookie string) {
			rec := f.request(http.MethodPost, "/v1/auth/logout-all", cookie, appOrigin, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("logout everywhere: status = %d: %s", rec.Code, rec.Body.String())
			}
			clearsTheSession(t, rec)
		}, "every token of this user was ended"},
		{"the token ended by a script", func(t *testing.T, f *sessionFixture, cookie string) {
			claims := tokenClaims(t, cookie)
			if err := f.deny.Revoke(t.Context(), claims["jti"].(string), time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}, "token was ended"},
		{"the user removed", func(t *testing.T, f *sessionFixture, cookie string) {
			delete(f.users.usersByID, "operator-1")
			delete(f.users.usersByEmail, authTestEmail)
		}, "account no longer exists"},
	}
	for _, tt := range ends {
		t.Run(tt.name, func(t *testing.T) {
			f := newSessionFixture(t)
			cookie := f.signIn(t)
			if rec := f.request(http.MethodGet, "/v1/positions", cookie, "", ""); rec.Code != http.StatusOK {
				t.Fatalf("before: status = %d: %s", rec.Code, rec.Body.String())
			}
			tt.end(t, f, cookie)
			protected, _ := routesOf(f.h)
			for _, r := range protected {
				t.Run(r.method+" "+r.path, func(t *testing.T) {
					rec := f.request(r.method, r.path, cookie, appOrigin, `{"reason":"must not happen"}`)
					if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "unauthorized" || !strings.Contains(rec.Body.String(), tt.want) {
						t.Fatalf("status = %d: %s, want 401 saying %q", rec.Code, rec.Body.String(), tt.want)
					}
					clearsTheSession(t, rec)
				})
			}
			if f.deleted() {
				t.Error("a refused session deleted a position")
			}
		})
	}
}

// A signed-out browser holds no cookie, so a script's logout leaves nothing to
// clear, and a bearer logout never sets one.
func TestALogoutWithABearerTokenSetsNoCookie(t *testing.T) {
	f := newSessionFixture(t)
	rec := f.do(http.MethodPost, "/v1/auth/logout", f.login(t), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	setsNoSessionCookie(t, rec)
}

// A logout that could not be recorded leaves the token valid, and the operator
// must be told so: the browser keeps its cookie then, since the session stands.
func TestALogoutThatCannotBeRecordedKeepsTheSession(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	f.deny.writeErr = errors.New("redis down")

	rec := f.request(http.MethodPost, "/v1/auth/logout", cookie, appOrigin, "")
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "auth_unavailable" {
		t.Errorf("status = %d: %s, want 503 auth_unavailable", rec.Code, rec.Body.String())
	}
	setsNoSessionCookie(t, rec)
}

// An outage is not an ended session: the answer is 503, which the browser does
// not take for being signed out, and the cookie is kept.
func TestWhenTheSessionCannotBeCheckedTheAnswerIs503AndTheCookieIsKept(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)

	for name, fail := range map[string]func(){
		"the denylist": func() { f.deny.readErr = errors.New("redis down") },
		"the users": func() {
			f.deny.readErr = nil
			f.spy.err = errors.New("database down")
		},
	} {
		t.Run(name, func(t *testing.T) {
			fail()
			rec := f.request(http.MethodGet, "/v1/auth/session", cookie, "", "")
			if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "auth_unavailable" {
				t.Errorf("status = %d: %s, want 503 auth_unavailable", rec.Code, rec.Body.String())
			}
			setsNoSessionCookie(t, rec)
			if strings.Contains(rec.Body.String(), "redis") || strings.Contains(rec.Body.String(), "database") {
				t.Errorf("the reply %q says what failed", rec.Body.String())
			}
		})
	}
}

// A request refused for its origin is not one for a session that ended, and the
// cookie is not cleared by it.
func TestARefusedOriginDoesNotEndTheSessionInTheBrowser(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	rec := f.request(http.MethodDelete, pendingRoute, cookie, otherOrigin, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
	setsNoSessionCookie(t, rec)
	if rec := f.request(http.MethodGet, "/v1/auth/session", cookie, "", ""); rec.Code != http.StatusOK {
		t.Errorf("the session after a refused origin: status = %d, want 200", rec.Code)
	}
}

// A browser signed in as someone else at the same time is another cookie: a new
// sign-in replaces it, and the first token stays valid for whoever holds it.
func TestSigningInAgainIssuesAnotherTokenAndLeavesTheFirstValid(t *testing.T) {
	f := newSessionFixture(t)
	first := f.signIn(t)
	time.Sleep(10 * time.Millisecond)
	second := f.signIn(t)
	if first == second || tokenClaims(t, first)["jti"] == tokenClaims(t, second)["jti"] {
		t.Error("two sign-ins gave the same token")
	}
	if rec := f.request(http.MethodGet, "/v1/auth/session", first, "", ""); rec.Code != http.StatusOK {
		t.Errorf("the first session after a second sign-in: status = %d", rec.Code)
	}
}

func TestHealthAndTheSessionStateTheEnvironmentTheAPIWasGiven(t *testing.T) {
	for _, env := range []config.Env{config.EnvDev, config.EnvCI, config.EnvProd} {
		t.Run(string(env), func(t *testing.T) {
			f := newSessionFixture(t)
			f.h.environment = env

			rec := f.request(http.MethodGet, "/v1/health", "", "", "")
			var health struct {
				Data struct {
					Environment config.Env `json:"environment"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || health.Data.Environment != env {
				t.Errorf("health says %q (%v), want %q", health.Data.Environment, err, env)
			}
			if got := readSession(t, f.request(http.MethodGet, "/v1/auth/session", f.signIn(t), "", "")).Environment; got != env {
				t.Errorf("the session says %q, want %q", got, env)
			}
		})
	}
}

// A handler that is told nothing says prod: the environment an unset GEMBO_ENV
// means, and the one a client should be most careful in.
func TestAHandlerToldNoEnvironmentSaysProd(t *testing.T) {
	h := NewHandler(nil, nil)
	if h.environment != config.EnvProd {
		t.Errorf("environment = %q, want prod", h.environment)
	}
	h = NewHandler(nil, nil, WithEnvironment(config.EnvCI))
	if h.environment != config.EnvCI {
		t.Errorf("environment = %q, want ci", h.environment)
	}
}

// What the API serves while someone is signed in must not outlive the session in
// a cache of the browser or of anything between.
func TestNoReplyOfTheAPIMayBeKept(t *testing.T) {
	f := newSessionFixture(t)
	cookie := f.signIn(t)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"health":             f.request(http.MethodGet, "/v1/health", "", "", ""),
		"a read":             f.request(http.MethodGet, "/v1/positions", cookie, "", ""),
		"the session":        f.request(http.MethodGet, "/v1/auth/session", cookie, "", ""),
		"a sign-in":          f.signInRequest(appOrigin, authTestEmail, authTestPassword),
		"a refusal":          f.request(http.MethodGet, "/v1/positions", "", "", ""),
		"a refused origin":   f.request(http.MethodDelete, pendingRoute, cookie, otherOrigin, ""),
		"a sign-in refused":  f.signInRequest(otherOrigin, authTestEmail, authTestPassword),
		"a login with token": f.request(http.MethodPost, "/v1/auth/login", "", "", `{"email":"`+authTestEmail+`","password":"`+authTestPassword+`"}`),
	} {
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, got)
		}
	}
}
