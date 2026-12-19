package api

// The feed's session (issue #275): the upgrade is authenticated by the bearer
// token or the browser's cookie, with the origin of the page that asks, and an
// open feed ends when its session does.
//
// Nothing here subscribes to a pair, so none of it needs Redis: the client below
// is never asked for anything.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	goredis "github.com/redis/go-redis/v9"
)

type socketFixture struct {
	*sessionFixture
	url string
}

func newSocketFixture(t *testing.T) *socketFixture {
	t.Helper()
	f := &socketFixture{sessionFixture: newSessionFixture(t)}
	rc := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1"}) // connects only when asked, which no test here does
	t.Cleanup(func() { _ = rc.Close() })
	f.h.redis = rc
	f.h.socketRecheck = 20 * time.Millisecond
	srv := httptest.NewServer(f.h)
	t.Cleanup(srv.Close)
	f.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/arbitrage/ws"
	return f
}

// dial opens the feed with these headers. It returns the reply of a refused
// upgrade, which is how a browser would see it.
func (f *socketFixture) dial(t *testing.T, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ws, resp, err := websocket.DefaultDialer.Dial(f.url, header)
	if ws != nil {
		t.Cleanup(func() { _ = ws.Close() })
	}
	return ws, resp, err
}

func withCookie(origin, cookie string) http.Header {
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	if cookie != "" {
		h.Set("Cookie", sessionCookieName+"="+cookie)
	}
	return h
}

func withBearer(origin, token string) http.Header {
	h := http.Header{"Authorization": {"Bearer " + token}}
	if origin != "" {
		h.Set("Origin", origin)
	}
	return h
}

func wantRefused(t *testing.T, resp *http.Response, err error, status int) {
	t.Helper()
	if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != status {
		got := 0
		if resp != nil {
			got = resp.StatusCode
		}
		t.Errorf("dial: status = %d, err = %v, want the upgrade refused with %d", got, err, status)
	}
}

// A page of another site can make the browser send the cookie to the feed, and a
// WebSocket is not held to the same-origin policy, so the API holds the upgrade
// to the origin: a feed another site opens would be the operator's own.
func TestTheFeedIsOpenedOnlyFromTheAppOrFromNoBrowser(t *testing.T) {
	f := newSocketFixture(t)
	cookie := f.signIn(t)
	token := f.login(t)

	t.Run("the app, with its session", func(t *testing.T) {
		ws, resp, err := f.dial(t, withCookie(appOrigin, cookie))
		if err != nil {
			t.Fatalf("dial: %v (%+v)", err, resp)
		}
		_ = ws
	})
	t.Run("a script with a token", func(t *testing.T) {
		if _, resp, err := f.dial(t, withBearer("", token)); err != nil {
			t.Fatalf("dial: %v (%+v)", err, resp)
		}
	})
	t.Run("a token from the app", func(t *testing.T) {
		if _, resp, err := f.dial(t, withBearer(appOrigin, token)); err != nil {
			t.Fatalf("dial: %v (%+v)", err, resp)
		}
	})

	t.Run("the cookie from another origin", func(t *testing.T) {
		_, resp, err := f.dial(t, withCookie(otherOrigin, cookie))
		wantRefused(t, resp, err, http.StatusForbidden)
	})
	t.Run("the cookie with no origin", func(t *testing.T) {
		_, resp, err := f.dial(t, withCookie("", cookie))
		wantRefused(t, resp, err, http.StatusForbidden)
	})
	t.Run("a token from another origin", func(t *testing.T) {
		_, resp, err := f.dial(t, withBearer(otherOrigin, token))
		wantRefused(t, resp, err, http.StatusForbidden)
	})
	t.Run("no session", func(t *testing.T) {
		_, resp, err := f.dial(t, withCookie(appOrigin, ""))
		wantRefused(t, resp, err, http.StatusUnauthorized)
	})
	t.Run("a session that ended", func(t *testing.T) {
		rec := f.request(http.MethodPost, "/v1/auth/logout", cookie, appOrigin, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("logout: %d", rec.Code)
		}
		_, resp, err := f.dial(t, withCookie(appOrigin, cookie))
		wantRefused(t, resp, err, http.StatusUnauthorized)
	})
}

// socketEnd is how a feed's connection ended, as its client read it. A read
// that times out cannot be repeated (it is final in gorilla/websocket), so the
// client reads in the background and a test looks at what it was told.
type socketEnd struct{ ended chan error }

func watchSocket(ws *websocket.Conn) *socketEnd {
	e := &socketEnd{ended: make(chan error, 1)}
	go func() {
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				e.ended <- err
				return
			}
		}
	}()
	return e
}

// stillOpen wants the feed not to have ended for this long.
func (e *socketEnd) stillOpen(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case err := <-e.ended:
		t.Fatalf("the feed ended while its session stood: %v", err)
	case <-time.After(d):
	}
}

// closeCode waits for the feed to say it is closing, and returns the code.
func (e *socketEnd) closeCode(t *testing.T, within time.Duration) int {
	t.Helper()
	select {
	case err := <-e.ended:
		var closed *websocket.CloseError
		if !errors.As(err, &closed) {
			t.Fatalf("the feed ended without a close code: %v", err)
		}
		return closed.Code
	case <-time.After(within):
		t.Fatalf("the feed did not close within %v", within)
	}
	return 0
}

// A feed opened with a session is not asked for anything again, so it is the API
// that ends it: when logout, logout everywhere, the user's removal or the end of
// the token's life ends the session, and when that cannot be told.
func TestAnOpenFeedEndsWithItsSession(t *testing.T) {
	ends := []struct {
		name string
		end  func(t *testing.T, f *socketFixture, token string)
		code int
	}{
		{"logout", func(t *testing.T, f *socketFixture, token string) {
			if rec := f.do(http.MethodPost, "/v1/auth/logout", token, ""); rec.Code != http.StatusOK {
				t.Fatalf("logout: %d: %s", rec.Code, rec.Body.String())
			}
		}, wsCloseSessionEnded},
		{"logout everywhere", func(t *testing.T, f *socketFixture, token string) {
			if rec := f.do(http.MethodPost, "/v1/auth/logout-all", token, ""); rec.Code != http.StatusOK {
				t.Fatalf("logout everywhere: %d: %s", rec.Code, rec.Body.String())
			}
		}, wsCloseSessionEnded},
		{"the user removed", func(t *testing.T, f *socketFixture, token string) {
			f.users.mu.Lock()
			defer f.users.mu.Unlock()
			delete(f.users.usersByID, "operator-1")
			delete(f.users.usersByEmail, authTestEmail)
		}, wsCloseSessionEnded},
		{"the denylist unreadable", func(t *testing.T, f *socketFixture, token string) {
			f.deny.mu.Lock()
			defer f.deny.mu.Unlock()
			f.deny.readErr = errors.New("redis down")
		}, wsCloseAuthUnavailable},
		{"the users unreadable", func(t *testing.T, f *socketFixture, token string) {
			f.spy.mu.Lock()
			defer f.spy.mu.Unlock()
			f.spy.err = errors.New("database down")
		}, wsCloseAuthUnavailable},
	}
	for _, tt := range ends {
		for _, how := range []string{"cookie", "bearer"} {
			t.Run(tt.name+" with a "+how, func(t *testing.T) {
				f := newSocketFixture(t)
				token := f.login(t)
				header := withBearer("", token)
				if how == "cookie" {
					token = f.signIn(t)
					header = withCookie(appOrigin, token)
				}
				ws, resp, err := f.dial(t, header)
				if err != nil {
					t.Fatalf("dial: %v (%+v)", err, resp)
				}

				// While the session stands the feed stays open, through many checks.
				end := watchSocket(ws)
				end.stillOpen(t, 150*time.Millisecond)

				tt.end(t, f, token)
				if got := end.closeCode(t, 2*time.Second); got != tt.code {
					t.Errorf("close code = %d, want %d", got, tt.code)
				}
			})
		}
	}
}

// The token's own life is the last bound on a feed: it ends when the token
// expires, with no check needed to find it out.
func TestAnOpenFeedEndsWhenItsTokenExpires(t *testing.T) {
	f := newSocketFixture(t)
	f.h.socketRecheck = time.Hour // only the expiry can end it
	token := tokenWithClaims(testJWTSecret, jwt.MapClaims{
		"sub": "operator-1",
		"exp": time.Now().Add(1500 * time.Millisecond).Unix(),
	})
	ws, resp, err := f.dial(t, withBearer("", token))
	if err != nil {
		t.Fatalf("dial: %v (%+v)", err, resp)
	}
	start := time.Now()
	if got := watchSocket(ws).closeCode(t, 5*time.Second); got != wsCloseSessionEnded {
		t.Errorf("close code = %d, want %d", got, wsCloseSessionEnded)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("closed after %v, want about the second the token had left", took)
	}
}

// One session's end is not another's: the feed of a second sign-in goes on.
func TestOneSessionEndingLeavesAnotherFeedOpen(t *testing.T) {
	f := newSocketFixture(t)
	first, second := f.signIn(t), func() string { time.Sleep(10 * time.Millisecond); return f.signIn(t) }()
	wsFirst, _, err := f.dial(t, withCookie(appOrigin, first))
	if err != nil {
		t.Fatal(err)
	}
	wsSecond, _, err := f.dial(t, withCookie(appOrigin, second))
	if err != nil {
		t.Fatal(err)
	}

	endFirst, endSecond := watchSocket(wsFirst), watchSocket(wsSecond)

	if rec := f.request(http.MethodPost, "/v1/auth/logout", first, appOrigin, ""); rec.Code != http.StatusOK {
		t.Fatalf("logout: %d", rec.Code)
	}
	if got := endFirst.closeCode(t, 2*time.Second); got != wsCloseSessionEnded {
		t.Errorf("the ended session's feed closed with %d, want %d", got, wsCloseSessionEnded)
	}
	endSecond.stillOpen(t, 200*time.Millisecond)
}
