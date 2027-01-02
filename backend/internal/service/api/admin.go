package api

import "net/http"

// Deleting the market data is staff's, through the admin API (issue #401): it is
// everybody's, and any signed-in user could ask it here. This API still serves
// the route, to refuse it and say what to do instead.
const msgFlushMoved = "only staff delete the market data, through the admin API, with gembo-admin flush"

func (h *Handler) handleFlushAll(w http.ResponseWriter, _ *http.Request) {
	writeErr(w, http.StatusForbidden, codeStaffOnly, msgFlushMoved)
}
