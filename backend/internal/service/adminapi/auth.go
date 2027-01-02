package adminapi

// Who may ask anything of the admin API: a user who is staff, signed in to this
// API. Its tokens are signed with a key of its own and name it, so that a token
// of the private API is none of its tokens, and the other way round. Whether the
// user is still staff is read on each request.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/pkg/apitoken"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
)

const (
	codeStaffOnly = "staff_only"
	msgStaffOnly  = "only staff use this API. To stop your own trading, pause it: gembo trading pause, against your own API"
	msgAuthUnread = "token check is unavailable: try again"
)

type contextKey struct{}

// staffUser is who a request is from.
type staffUser struct {
	ID        string
	Email     string
	TokenID   string
	ExpiresAt time.Time
	IsStaff   bool
}

func staffFrom(ctx context.Context) staffUser {
	u, _ := ctx.Value(contextKey{}).(staffUser)
	return u
}

func unauthorized(w http.ResponseWriter, message string) {
	envelope.Fail(w, http.StatusUnauthorized, "unauthorized", message)
}

func unavailable(w http.ResponseWriter, message string) {
	envelope.Fail(w, http.StatusServiceUnavailable, "auth_unavailable", message)
}

// requireStaff serves next to whoever requireToken lets through who is staff
// now.
func (h *Handler) requireStaff(next http.HandlerFunc) http.HandlerFunc {
	return h.requireToken(func(w http.ResponseWriter, r *http.Request) {
		if au := staffFrom(r.Context()); !au.IsStaff {
			slog.Warn("admin api: refused, not staff", "user_id", au.ID, "path", r.URL.Path)
			envelope.Fail(w, http.StatusForbidden, codeStaffOnly, msgStaffOnly)
			return
		}
		next(w, r)
	})
}

// requireToken serves next to a bearer token of this API that has not ended and
// whose user still exists. The denylist and the user are read on each request;
// when either cannot be read nothing is let through.
func (h *Handler) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const scheme = "Bearer "
		header := r.Header.Get("Authorization")
		if header == "" {
			unauthorized(w, "authentication required")
			return
		}
		if !strings.HasPrefix(header, scheme) {
			unauthorized(w, "authorization header must use Bearer scheme")
			return
		}
		token, err := apitoken.Parse(h.secret, apitoken.AdminAudience, header[len(scheme):])
		if err != nil {
			unauthorized(w, err.Error())
			return
		}
		status, err := h.denylist.Lookup(r.Context(), token.ID, token.UserID)
		if err != nil {
			slog.Error("check token against the denylist", "user_id", token.UserID, "token_id", token.ID, "error", err)
			unavailable(w, msgAuthUnread)
			return
		}
		if err := apitoken.Ended(status, token.IssuedAt); err != nil {
			unauthorized(w, err.Error())
			return
		}
		user, err := h.users.GetUserByID(r.Context(), token.UserID)
		if err != nil {
			slog.Error("check token's user", "user_id", token.UserID, "token_id", token.ID, "error", err)
			unavailable(w, msgAuthUnread)
			return
		}
		if user == nil {
			unauthorized(w, "account no longer exists")
			return
		}
		au := staffUser{ID: user.ID, Email: user.Email, TokenID: token.ID, ExpiresAt: token.ExpiresAt, IsStaff: user.IsStaff}
		next(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, au)))
	}
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token string `json:"token"`
}

// handleLogin signs a member of staff in. A wrong email or password is answered
// as the private API answers it; only someone who has shown the password is told
// that they are not staff.
func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		envelope.Fail(w, http.StatusBadRequest, "invalid_body", "request body must be valid JSON")
		return
	}
	if req.Email == "" || req.Password == "" {
		envelope.Fail(w, http.StatusBadRequest, "missing_fields", "email and password are required")
		return
	}
	user, err := h.users.GetUserByEmail(r.Context(), req.Email)
	if err != nil {
		slog.Error("admin login", "error", err)
		envelope.Fail(w, http.StatusInternalServerError, "internal_error", "failed to look up user")
		return
	}
	if user == nil || bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Password)) != nil {
		envelope.Fail(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}
	if !user.IsStaff {
		slog.Warn("admin login refused: not staff", "user_id", user.ID)
		envelope.Fail(w, http.StatusForbidden, codeStaffOnly, msgStaffOnly)
		return
	}
	token, err := apitoken.Issue(h.secret, apitoken.AdminAudience, user.ID, user.Email, h.now(), h.tokenTTL)
	if err != nil {
		slog.Error("admin login", "error", err)
		envelope.Fail(w, http.StatusInternalServerError, "internal_error", "failed to sign token")
		return
	}
	slog.Info("staff signed in", "user_id", user.ID, "token_id", token.ID)
	envelope.OK(w, loginResponse{Token: token.Signed})
}

type logoutResponse struct {
	Revoked bool `json:"revoked"`
}

// handleLogout ends the token the request came with.
func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	au := staffFrom(r.Context())
	if err := h.denylist.Revoke(r.Context(), au.TokenID, au.ExpiresAt); err != nil {
		slog.Error("revoke token", "user_id", au.ID, "token_id", au.TokenID, "error", err)
		unavailable(w, "the token could not be ended: it stays valid until it expires")
		return
	}
	envelope.OK(w, logoutResponse{Revoked: true})
}

// handleLogoutAll ends every token of the signed-in user, of this API and of the
// private one: the two read one list.
func (h *Handler) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	au := staffFrom(r.Context())
	if err := h.denylist.RevokeUser(r.Context(), au.ID, h.now(), h.tokenTTL); err != nil {
		slog.Error("revoke tokens of user", "user_id", au.ID, "token_id", au.TokenID, "error", err)
		unavailable(w, "the tokens could not be ended: they stay valid until they expire")
		return
	}
	slog.Warn("every token of a user ended", "user_id", au.ID, "token_id", au.TokenID)
	envelope.OK(w, logoutResponse{Revoked: true})
}

type accountView struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// handleAccount says who is signed in, which "gembo-admin auth status" asks.
func (h *Handler) handleAccount(w http.ResponseWriter, r *http.Request) {
	au := staffFrom(r.Context())
	envelope.OK(w, accountView{ID: au.ID, Email: au.Email})
}
