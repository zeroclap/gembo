package api

// The browser's session (issue #275, task 4 of epic #270).
//
// The operator's browser holds no token it can read. POST /v1/auth/session signs
// in as POST /v1/auth/login does, and puts the same token in an HttpOnly cookie
// instead of the reply, so that no script on the page can read it, copy it to
// storage or send it elsewhere. requireAuth accepts that cookie in place of an
// Authorization header and judges the token the same way, so logout, logout
// everywhere, the denylist and a deleted user end a browser's session exactly as
// they end a script's. There is one way to authenticate, and the cookie is only
// another place to carry the token.
//
// What a cookie adds is that the browser sends it whoever asked, so a request
// that came with it is held to its origin (checkOrigin): the origin of every
// write, and of the upgrade to a WebSocket, must be one the API was told is the
// browser app (server.web_origins). With none configured the API issues no
// session and accepts none. The cookie is also SameSite=Strict, which keeps it
// off a request another site starts, and its __Host- prefix keeps another
// subdomain from setting it: both are browser rules, and the origin check does
// not rely on either.

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/config"
)

// sessionCookieName names the cookie that holds the browser's token. The
// __Host- prefix makes a browser refuse it unless it is Secure, has Path=/ and
// names no Domain, so that it belongs to the one host that set it.
const sessionCookieName = "__Host-gembo_session"

// WithWebOrigins names the origins of the browser app that may hold a session
// (config.Config.WebOriginList checks them). Without any the API sets no session
// cookie and takes none from a request.
func WithWebOrigins(origins ...string) HandlerOption {
	return func(h *Handler) {
		h.webOrigins = make(map[string]bool, len(origins))
		for _, o := range origins {
			h.webOrigins[strings.TrimSpace(o)] = true
		}
	}
}

// WithEnvironment says which environment this API is, as GEMBO_ENV gave it. It is
// served in health and with the session, so that the operator's browser says
// where it is signed in and never guesses it from its own address. A handler
// that is told nothing says prod, the environment an unset GEMBO_ENV means and
// the one to be most careful in.
func WithEnvironment(env config.Env) HandlerOption {
	return func(h *Handler) { h.environment = env }
}

// setSessionCookie gives the browser its token, until the token expires.
func setSessionCookie(w http.ResponseWriter, token string, expiresAt, now time.Time) {
	maxAge := int(expiresAt.Sub(now).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true, // browsers keep a Secure cookie from http://localhost too
		SameSite: http.SameSiteStrictMode,
	})
}

// clearSessionCookie tells the browser to drop its session.
func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}

// codeOriginRefused is the code of a request that came with a session cookie
// from an origin the API was not given, or from none where one is needed.
const codeOriginRefused = "origin_refused"

// checkOrigin holds a request that came with the session cookie to the origins
// of the browser app. A browser states its origin on every request that is not a
// plain read from the page's own origin, so:
//
//   - an Origin that is not one of the configured ones is refused, on any method;
//   - no Origin is refused for a write and for the upgrade to a WebSocket, which
//     is a GET that no browser rule keeps from another site, and accepted for
//     an ordinary read, which another site cannot read the reply of.
//
// The check is made before the token is read, so that a forged request costs no
// database read.
func (h *Handler) checkOrigin(r *http.Request) *authFailure {
	if origin := r.Header.Get("Origin"); origin != "" {
		if !h.webOrigins[origin] {
			return &authFailure{http.StatusForbidden, codeOriginRefused, "this origin may not use the session"}
		}
		return nil
	}
	if isSafeMethod(r.Method) && !websocket.IsWebSocketUpgrade(r) {
		return nil
	}
	return &authFailure{http.StatusForbidden, codeOriginRefused, "a write or a socket opened with the session must state its origin"}
}

func isSafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// checkSocketOrigin is the upgrader's check of the page that opens a socket. A
// request with no Origin is not from a browser, and a bearer token or the
// session cookie has been judged by requireAuth already (which refuses the
// cookie without an origin); one with an Origin must name the browser app.
func (h *Handler) checkSocketOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || h.webOrigins[origin]
}

// sessionUser is who a session is for.
type sessionUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// sessionView is what the browser is told of its session: who it is signed in
// as, in which environment, and until when. The token is not in it.
type sessionView struct {
	User        sessionUser `json:"user"`
	Environment config.Env  `json:"environment"`
	// ExpiresAt is when the session ends by itself. It can end sooner, by logout
	// or by the user's removal, which the browser learns by a 401.
	ExpiresAt time.Time `json:"expires_at"`
	// Permissions is what this session may do and, if not, why (browser_switch.go).
	Permissions sessionPermissions `json:"permissions"`
}

func (h *Handler) viewSession(au authUser) sessionView {
	return sessionView{
		User:        sessionUser{ID: au.ID, Email: au.Email},
		Environment: h.environment,
		ExpiresAt:   au.ExpiresAt.UTC(),
		Permissions: h.permissionsOf(au),
	}
}

// handleCreateSession signs a browser in: the checks and the token of
// POST /v1/auth/login, and the token goes into the session cookie and not the
// reply. The reply says who is signed in, where, and until when.
//
// The request must come from a configured origin, whatever the credentials: a
// page of another site that could post a login could sign the operator's browser
// in as someone else (login CSRF).
func (h *Handler) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	if len(h.webOrigins) == 0 {
		writeErr(w, http.StatusServiceUnavailable, "sessions_unavailable",
			"browser sessions are off: set server.web_origins (GEMBO_WEB_ORIGINS) to the origin of the app")
		return
	}
	// A POST that states no origin is refused here as it is for every write.
	if fail := h.checkOrigin(r); fail != nil {
		writeErr(w, fail.status, fail.code, fail.message)
		return
	}

	user, ok := h.checkLogin(w, r)
	if !ok {
		return
	}
	issued, err := h.issueToken(user.ID, user.Email, time.Now())
	if err != nil {
		slog.Error("create session", "user_id", user.ID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to sign token")
		return
	}

	setSessionCookie(w, issued.token, issued.expiresAt, issued.issuedAt)
	slog.Info("session started", "user_id", user.ID, "token_id", issued.id)
	// What is told is of the session just made, so of one that came by cookie.
	writeOK(w, h.viewSession(authUser{
		ID: user.ID, Email: user.Email, TokenID: issued.id, IssuedAt: issued.issuedAt, ExpiresAt: issued.expiresAt,
		ViaCookie: true, CanResume: user.CanResume,
	}))
}

// handleGetSession says who the request is signed in as, in which environment and
// until when: how the browser finds out, after a reload or when another tab
// signed in or out, whether it has a session. A 401 means there is none (or that
// it ended) and a 503 that the API cannot say, which the browser tells apart.
func (h *Handler) handleGetSession(w http.ResponseWriter, r *http.Request) {
	au, ok := userFromContext(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	writeOK(w, h.viewSession(au))
}
