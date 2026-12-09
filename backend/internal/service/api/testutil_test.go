package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zeroclap/gembo/internal/store"
)

const testJWTSecret = "test-secret"

// testToken returns a signed JWT token suitable for use in tests.
func testToken() string { return tokenSignedWith(testJWTSecret) }

var testTokenSeq atomic.Int64

// tokenSignedWith returns an unexpired JWT token signed with secret. It has an
// id of its own, as every token the API issues has (issue #112).
func tokenSignedWith(secret string) string {
	return tokenWithClaims(secret, jwt.MapClaims{})
}

// tokenWithClaims signs the claims of a test token, with those given taking the
// place of the defaults. A claim given as nil is left out.
func tokenWithClaims(secret string, override jwt.MapClaims) string {
	claims := jwt.MapClaims{
		"sub":   "test-user-id",
		"email": "test@example.com",
		"jti":   "test-token-" + strconv.FormatInt(testTokenSeq.Add(1), 10),
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
	}
	for k, v := range override {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := t.SignedString([]byte(secret))
	if err != nil {
		panic("tokenWithClaims: " + err.Error())
	}
	return signed
}

// newAuthRequest is a drop-in replacement for httptest.NewRequest that
// automatically attaches a valid Bearer token so protected routes pass auth.
func newAuthRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Authorization", "Bearer "+testToken())
	return req
}

// fakeDenylist is store.TokenDenylist in memory. It forgets an entry when the
// token it ends would have expired, as Redis does, so that a test can say what
// a token that outlived its entry does. A test sets readErr or writeErr to make
// the list unavailable.
type fakeDenylist struct {
	mu       sync.Mutex
	revoked  map[string]time.Time // token id -> when the token expires
	readErr  error
	writeErr error
	reads    int
}

var _ store.TokenDenylist = (*fakeDenylist)(nil)

func newFakeDenylist() *fakeDenylist {
	return &fakeDenylist{revoked: map[string]time.Time{}}
}

func (d *fakeDenylist) Revoke(_ context.Context, tokenID string, expiresAt time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.writeErr != nil {
		return d.writeErr
	}
	if tokenID == "" {
		return errors.New("no token id")
	}
	d.revoked[tokenID] = expiresAt
	return nil
}

func (d *fakeDenylist) Revoked(_ context.Context, tokenID string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	if d.readErr != nil {
		return false, d.readErr
	}
	expiresAt, ok := d.revoked[tokenID]
	return ok && time.Now().Before(expiresAt.Add(time.Minute)), nil
}

func (d *fakeDenylist) readCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads
}
