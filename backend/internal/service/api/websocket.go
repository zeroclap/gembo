package api

// The live feed itself is marketapi's (market.go). What is here is the session of
// an open socket, which is the private API's alone.

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// The close codes of a socket whose session is over (issue #275), in the range
// WebSocket keeps for applications and numbered as the HTTP status that the same
// news has: 4401 for a session that ended or expired, and 4503 for one that
// could not be checked. A browser tells the two apart as it does a 401 from a
// 503, and signs in again only after the first.
const (
	wsCloseSessionEnded    = 4401
	wsCloseAuthUnavailable = 4503
)

// socketSessionRecheck is how often an open socket asks whether its session still
// stands. A revoked session is heard by the feed at the latest this long after.
const socketSessionRecheck = 5 * time.Second

// watchSession closes the socket when the session it was opened with ends: at the
// time the token expires, or when a check, every socketSessionRecheck, finds that
// it was ended by logout, by logout everywhere or by the user's removal (the same
// checks as for a request, sessionStillValid). When the check itself cannot be
// made the socket is closed as well, for the reason requireAuth refuses a request
// then: nothing is accepted on the strength of an outage. It ends when ctx does.
func (h *Handler) watchSession(ctx context.Context, conn *websocket.Conn, au authUser, end context.CancelFunc) {
	closeSocket := func(code int, reason string) {
		// WriteControl may run beside the feed's own writes. A client that has
		// stopped reading is closed by the deferred Close all the same.
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
		end()
	}

	expiry := time.NewTimer(time.Until(au.ExpiresAt))
	defer expiry.Stop()
	every := h.socketRecheck
	if every <= 0 {
		every = socketSessionRecheck
	}
	tick := time.NewTicker(every)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			closeSocket(wsCloseSessionEnded, "session expired")
			return
		case <-tick.C:
			_, fail := h.sessionStillValid(ctx, au)
			if fail == nil {
				continue
			}
			if ctx.Err() != nil {
				return // the client left, and the read failed with it
			}
			if fail.status == http.StatusUnauthorized {
				slog.Info("websocket closed: session ended", "user_id", au.ID, "token_id", au.TokenID)
				closeSocket(wsCloseSessionEnded, "session ended")
			} else {
				slog.Warn("websocket closed: session cannot be checked", "user_id", au.ID, "token_id", au.TokenID)
				closeSocket(wsCloseAuthUnavailable, "session cannot be checked")
			}
			return
		}
	}
}
