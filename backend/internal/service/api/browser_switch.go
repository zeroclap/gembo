package api

// The browser order switch (issue #396, part of #390).
//
// A browser session may not send orders unless the server says so
// (server.browser_trading, off by default). With it off, requireBrowserTrading
// refuses, from a request that signed in with the session cookie, every route
// that the table in routes.go registers with trading: opening and arming,
// closing, changing a size, adding margin, creating or changing rules, switching
// automatic top-up or closing before a liquidation on, and resuming the order
// guard. Everything that only stops or lowers something stays: Halt, previews
// and simulations, cancelling a deal or rules, deleting a pending position and
// switching a protection off.
//
// The switch is here and not in the page, so that no fault of the page can send
// an order. It is about how a request signed in: a bearer token, which is what
// gembo uses, is not held to it. It approves nothing by itself: every check of
// the handlers, the order guard and position-manager are as they are without it.

import "net/http"

// codeBrowserTradingOff is the code of a request the browser order switch
// refuses, and the reason the session gives for what it may not do.
const codeBrowserTradingOff = "browser_trading_off"

const msgBrowserTradingOff = "trading from the browser is switched off on this server; use gembo"

// msgBrowserResumeTradingOff is the same refusal of ending one's own pause,
// which names the command that does it (issue #398).
const msgBrowserResumeTradingOff = "trading from the browser is switched off on this server; use gembo trading resume"

// WithBrowserTrading sets the browser order switch (config server.browser_trading).
// A handler that is told nothing has it off.
func WithBrowserTrading(on bool) HandlerOption {
	return func(h *Handler) { h.browserTrading = on }
}

// switchedOff says whether the browser order switch holds this user's request:
// it came with the session cookie and the switch is off.
func (h *Handler) switchedOff(au authUser) bool {
	return au.ViaCookie && !h.browserTrading
}

// requireBrowserTrading refuses a browser session while the switch is off,
// before anything of the request is read, so that nothing is stored, signalled
// or kept as a refused deal. It runs inside requireAuth.
func (h *Handler) requireBrowserTrading(message string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		au, ok := userFromContext(r.Context())
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if h.switchedOff(au) {
			writeErr(w, http.StatusForbidden, codeBrowserTradingOff, message)
			return
		}
		next(w, r)
	}
}

// permission says whether a session may do something and, if not, why: the code
// and message the API would refuse it with.
type permission struct {
	Allowed bool   `json:"allowed"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func allowed() permission { return permission{Allowed: true} }

func refused(code, message string) permission { return permission{Code: code, Message: message} }

// sessionPermissions is what a session may do that is not every session's. What
// it does not name, halting above all, any signed-in user may ask for. It is
// told so that a client can say why a control cannot be used; the routes decide,
// each time, whatever a client was told.
type sessionPermissions struct {
	// Trade is the routes the browser order switch holds, resuming after a halt
	// apart; ending one's own pause is one of them.
	Trade permission `json:"trade"`
	// Resume is clearing the kill switch: the browser order switch, and the
	// user's own right to (handleResumeOrderGuard).
	Resume permission `json:"resume"`
}

func (h *Handler) permissionsOf(au authUser) sessionPermissions {
	out := sessionPermissions{Trade: allowed(), Resume: allowed()}
	if !au.CanResume {
		out.Resume = refused(codeResumeNotAllowed, msgResumeNotAllowed)
	}
	if h.switchedOff(au) {
		out.Trade = refused(codeBrowserTradingOff, msgBrowserTradingOff)
		out.Resume = out.Trade
	}
	return out
}
