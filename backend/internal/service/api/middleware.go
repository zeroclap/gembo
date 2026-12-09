package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type authContextKey string

const authUserContextKey authContextKey = "auth_user"

type authUser struct {
	ID    string
	Email string
	// TokenID and ExpiresAt name the token this request came with, so that
	// logout ends that one and no other.
	TokenID   string
	ExpiresAt time.Time
}

func userFromContext(ctx context.Context) (authUser, bool) {
	u, ok := ctx.Value(authUserContextKey).(authUser)
	return u, ok
}

// requireAuth is an HTTP middleware that validates a Bearer JWT token.
// It returns 401 Unauthorized when the token is missing, invalid, expired, was
// ended by logout, or belongs to a user that no longer exists (issue #112).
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
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}

		const prefix = "Bearer "
		if !strings.HasPrefix(authHeader, prefix) {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "authorization header must use Bearer scheme")
			return
		}

		tokenStr := authHeader[len(prefix):]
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
			writeErr(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}

		claims, ok := token.Claims.(jwt.MapClaims)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "invalid token claims")
			return
		}

		userID, ok := claims["sub"].(string)
		if !ok || userID == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "invalid token subject")
			return
		}

		tokenID, ok := claims["jti"].(string)
		if !ok || tokenID == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "token has no id: sign in again")
			return
		}
		expiresAt, err := claims.GetExpirationTime()
		if err != nil || expiresAt == nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "invalid token expiry")
			return
		}

		issuedAt, err := claims.GetIssuedAt()
		if err != nil || issuedAt == nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "token has no issue time: sign in again")
			return
		}

		if h.denylist == nil {
			writeErr(w, http.StatusServiceUnavailable, "auth_unavailable", "token check is not configured")
			return
		}
		status, err := h.denylist.Lookup(r.Context(), tokenID, userID)
		if err != nil {
			slog.Error("check token against the denylist", "user_id", userID, "token_id", tokenID, "error", err)
			writeErr(w, http.StatusServiceUnavailable, "auth_unavailable", "token check is unavailable: try again")
			return
		}
		if status.Ended {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "token was ended: sign in again")
			return
		}
		if status.IssuedThroughCutoff(issuedAt.Time) {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "every token of this user was ended: sign in again")
			return
		}

		// The token says who it was issued to; whether that user still exists is
		// for the database to say. Without this a deleted user's token goes on
		// working until it expires.
		if h.userStore != nil {
			user, err := h.userStore.GetUserByID(r.Context(), userID)
			if err != nil {
				slog.Error("check token's user", "user_id", userID, "token_id", tokenID, "error", err)
				writeErr(w, http.StatusServiceUnavailable, "auth_unavailable", "token check is unavailable: try again")
				return
			}
			if user == nil {
				writeErr(w, http.StatusUnauthorized, "unauthorized", "account no longer exists")
				return
			}
		}

		email, _ := claims["email"].(string)
		ctx := context.WithValue(r.Context(), authUserContextKey, authUser{
			ID: userID, Email: email, TokenID: tokenID, ExpiresAt: expiresAt.Time,
		})

		next(w, r.WithContext(ctx))
	}
}
