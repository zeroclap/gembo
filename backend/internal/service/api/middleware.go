package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

type authContextKey string

const authUserContextKey authContextKey = "auth_user"

type authUser struct {
	ID    string
	Email string
	// TokenID, IssuedAt and ExpiresAt name the token this request came with, so
	// that logout ends that one and no other, and so that an open socket can ask
	// again whether it still stands (websocket.go).
	TokenID   string
	IssuedAt  time.Time
	ExpiresAt time.Time
	// ViaCookie is true when the token came in the browser's session cookie and
	// not in an Authorization header (session.go).
	ViaCookie bool
	// CanResume is the user's right to clear the order guard's kill switch, as
	// read with this request, for what the session is told it may do. The route
	// that clears it reads the user again.
	CanResume bool
}

func userFromContext(ctx context.Context) (authUser, bool) {
	u, ok := ctx.Value(authUserContextKey).(authUser)
	return u, ok
}

// authFailure is why a request or a token is not accepted, as the API answers
// it: 401 when the credential is missing, wrong, ended or expired, and 503 when
// whether it is still good cannot be read.
type authFailure struct {
	status  int
	code    string
	message string
}

func unauthorized(message string) *authFailure {
	return &authFailure{http.StatusUnauthorized, "unauthorized", message}
}

func authUnavailable(message string) *authFailure {
	return &authFailure{http.StatusServiceUnavailable, "auth_unavailable", message}
}

// requireAuth is an HTTP middleware that validates the JWT a request comes with:
// a Bearer token in the Authorization header, or, for the browser app, the same
// token in its session cookie (session.go; issue #275). It returns 401
// Unauthorized when the token is missing, invalid, expired, was ended by logout,
// or belongs to a user that no longer exists (issue #112).
//
// A request that came with the cookie is also held to its origin
// (checkOrigin): a browser sends the cookie whoever asked it to, so the origin
// of every write and of the opening of a socket must be one the API was given.
// A bearer token needs no such check, since no page can make the browser add
// one. One path, authenticate, judges the token either way: the denylist, the
// logout-everywhere cutoff and the deleted-user check are the same.
//
// A token must state when it expires, when it was issued, and carry an id
// ("jti"): without the first its entry in the denylist could never be dropped,
// without the second it could not be told from one issued after its user ended
// every token, and without the third it could never be ended on its own. A token
// issued before ids existed is therefore refused, and its holder signs in again.
//
// A token is ended by its id (logout), or because its user ended every token
// issued through a second (logout everywhere): see store.TokenStatus. Both are
// one read of the denylist.
//
// Two reads are made per request, the denylist first (Redis) and then the user
// (PostgreSQL, by primary key), so that a token that was ended costs no database
// read. Neither is cached: a deleted user's token is refused on the very next
// request. When either cannot be read, or the handler has no denylist, the
// answer is 503 and nothing is let through: a token that may have been ended is
// not accepted on the strength of an outage.
//
// A handler with no user store has no accounts to look up (it has no database,
// and its login says so): there the signature, expiry and denylist are all that
// is checked. That is how the public e2e runs the api.
func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, viaCookie, fail := h.credentialOf(r)
		if fail != nil {
			writeAuthFailure(w, fail, false)
			return
		}
		if viaCookie {
			if fail := h.checkOrigin(r); fail != nil {
				writeAuthFailure(w, fail, false)
				return
			}
		}

		au, fail := h.authenticate(r.Context(), token)
		if fail != nil {
			// A session the API no longer accepts is not worth keeping in the
			// browser: it is told to drop it.
			writeAuthFailure(w, fail, viaCookie)
			return
		}
		au.ViaCookie = viaCookie

		next(w, r.WithContext(context.WithValue(r.Context(), authUserContextKey, au)))
	}
}

// writeAuthFailure answers with fail. A 401 to a request that came with the
// session cookie also clears it.
func writeAuthFailure(w http.ResponseWriter, fail *authFailure, clearSession bool) {
	if clearSession && fail.status == http.StatusUnauthorized {
		clearSessionCookie(w)
	}
	writeErr(w, fail.status, fail.code, fail.message)
}

// credentialOf returns the token a request carries, and whether it came in the
// session cookie. An Authorization header decides: a request that has one is
// judged by it alone, whatever cookies it holds, and a wrong header is never
// replaced by a cookie. Without a header, the cookie counts only when the API
// has been given the origins of a browser app: with none it issues no session
// and takes none.
func (h *Handler) credentialOf(r *http.Request) (token string, viaCookie bool, fail *authFailure) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		if len(h.webOrigins) > 0 {
			if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
				return c.Value, true, nil
			}
		}
		return "", false, unauthorized("authentication required")
	}

	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return "", false, unauthorized("authorization header must use Bearer scheme")
	}
	return authHeader[len(prefix):], false, nil
}

// authenticate says who a token is for, or why it is not accepted: its
// signature, claims and expiry, then whether it was ended (sessionStillValid).
func (h *Handler) authenticate(ctx context.Context, tokenStr string) (authUser, *authFailure) {
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, jwt.ErrSignatureInvalid
		}
		// jwt accepts an empty HMAC key, which anyone can sign with.
		if h.jwtSecret == "" {
			return nil, jwt.ErrTokenUnverifiable
		}
		return []byte(h.jwtSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !token.Valid {
		return authUser{}, unauthorized("invalid or expired token")
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return authUser{}, unauthorized("invalid token claims")
	}

	userID, ok := claims["sub"].(string)
	if !ok || userID == "" {
		return authUser{}, unauthorized("invalid token subject")
	}

	tokenID, ok := claims["jti"].(string)
	if !ok || tokenID == "" {
		return authUser{}, unauthorized("token has no id: sign in again")
	}
	expiresAt, err := claims.GetExpirationTime()
	if err != nil || expiresAt == nil {
		return authUser{}, unauthorized("invalid token expiry")
	}

	issuedAt, err := claims.GetIssuedAt()
	if err != nil || issuedAt == nil {
		return authUser{}, unauthorized("token has no issue time: sign in again")
	}

	email, _ := claims["email"].(string)
	au := authUser{
		ID: userID, Email: email, TokenID: tokenID, IssuedAt: issuedAt.Time, ExpiresAt: expiresAt.Time,
	}
	user, fail := h.sessionStillValid(ctx, au)
	if fail != nil {
		return authUser{}, fail
	}
	if user != nil {
		au.Email = user.Email // the account's own, not what the token said when it was issued
		au.CanResume = user.CanResume
	}
	return au, nil
}

// sessionStillValid says whether a token that was once accepted still is: that
// it was not ended, that its user did not end every token since, and that its
// user still exists. It reads the denylist first and then the user, as
// requireAuth documents, and nothing is cached. An open socket asks it again
// every few seconds (websocket.go), so that a session that ends is not heard
// until the connection drops.
//
// It returns the user when the handler has a user store.
func (h *Handler) sessionStillValid(ctx context.Context, au authUser) (*domain.User, *authFailure) {
	if h.denylist == nil {
		return nil, authUnavailable("token check is not configured")
	}
	status, err := h.denylist.Lookup(ctx, au.TokenID, au.ID)
	if err != nil {
		slog.Error("check token against the denylist", "user_id", au.ID, "token_id", au.TokenID, "error", err)
		return nil, authUnavailable("token check is unavailable: try again")
	}
	if status.Ended {
		return nil, unauthorized("token was ended: sign in again")
	}
	if status.IssuedThroughCutoff(au.IssuedAt) {
		return nil, unauthorized("every token of this user was ended: sign in again")
	}

	// The token says who it was issued to; whether that user still exists is
	// for the database to say. Without this a deleted user's token goes on
	// working until it expires.
	if h.userStore == nil {
		return nil, nil
	}
	user, err := h.userStore.GetUserByID(ctx, au.ID)
	if err != nil {
		slog.Error("check token's user", "user_id", au.ID, "token_id", au.TokenID, "error", err)
		return nil, authUnavailable("token check is unavailable: try again")
	}
	if user == nil {
		return nil, unauthorized("account no longer exists")
	}
	return user, nil
}
