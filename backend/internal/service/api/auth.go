package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token string `json:"token"`
}

type logoutResponse struct {
	Revoked bool `json:"revoked"`
}

// newTokenID returns an id for one token: 128 random bits, so that it can be
// neither guessed nor reused. Logout ends a token by this id (issue #112).
func newTokenID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate token id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// handleLogin authenticates a user by email/password and returns a JWT.
func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "request body must be valid JSON")
		return
	}
	if req.Email == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "missing_fields", "email and password are required")
		return
	}

	if h.userStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "auth_unavailable", "authentication requires a database connection")
		return
	}

	user, err := h.userStore.GetUserByEmail(r.Context(), req.Email)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to look up user")
		return
	}
	if user == nil {
		writeErr(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Password)); err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}

	tokenID, err := newTokenID()
	if err != nil {
		slog.Error("login", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to sign token")
		return
	}
	now := time.Now()
	claims := jwt.MapClaims{
		"sub":   user.ID,
		"email": user.Email,
		"jti":   tokenID,
		"exp":   now.Add(h.tokenTTL).Unix(),
		"iat":   now.Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(h.jwtSecret))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to sign token")
		return
	}

	writeOK(w, loginResponse{Token: signed})
}

// handleLogout ends the token the request came with, and only that one: the
// operator's other sessions, on other machines, go on. The token is refused from
// now on, by every route, until the time it would have expired anyway.
//
// Logging out twice with one token cannot happen: the second request carries a
// token the first already ended, and requireAuth refuses it before this runs.
func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	au, ok := userFromContext(r.Context())
	if !ok || au.TokenID == "" {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if err := h.denylist.Revoke(r.Context(), au.TokenID, au.ExpiresAt); err != nil {
		// The token is still valid, and the operator must be told so.
		slog.Error("revoke token", "user_id", au.ID, "token_id", au.TokenID, "error", err)
		writeErr(w, http.StatusServiceUnavailable, "auth_unavailable", "the token could not be ended: it stays valid until it expires")
		return
	}
	slog.Info("token revoked", "user_id", au.ID, "token_id", au.TokenID)
	writeOK(w, logoutResponse{Revoked: true})
}

// handleLogoutAll ends every token of the signed-in user, on every machine,
// including the one this request came with: a suspected leak, say, where no one
// can tell which copy to end. Other users' tokens go on.
//
// "Every" is every token issued through this second. The token's issue time is
// in whole seconds, so one issued in the same second, before or after, is ended
// too, and a login made at once afterwards is refused and has to be made again a
// second later. A token issued a second or more later is accepted.
func (h *Handler) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	au, ok := userFromContext(r.Context())
	if !ok || au.ID == "" {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	// A token lives h.tokenTTL, so the cutoff has no more to end after that long.
	if err := h.denylist.RevokeUser(r.Context(), au.ID, time.Now(), h.tokenTTL); err != nil {
		// Every token is still valid, and the operator must be told so.
		slog.Error("revoke tokens of user", "user_id", au.ID, "token_id", au.TokenID, "error", err)
		writeErr(w, http.StatusServiceUnavailable, "auth_unavailable", "the tokens could not be ended: they stay valid until they expire")
		return
	}
	slog.Warn("every token of a user ended", "user_id", au.ID, "token_id", au.TokenID)
	writeOK(w, logoutResponse{Revoked: true})
}
