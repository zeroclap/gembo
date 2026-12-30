package api

// How near its limit a figure of an entry or exit rule must be for a user to be
// told that the rule is close (issue #371). position-manager's rule watcher
// reads the distances; these routes show and set those of the signed-in user
// alone.

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// WithRuleWarningStore sets the store behind the rule warning routes.
func WithRuleWarningStore(s store.RuleWarningStore) HandlerOption {
	return func(h *Handler) { h.ruleWarnings = s }
}

func (h *Handler) requireRuleWarnings(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	if h.ruleWarnings == nil {
		writeErr(w, http.StatusServiceUnavailable, "rule_warnings_unavailable",
			"rule warnings require a configured database")
		return authUser{}, false
	}
	return h.currentAuthUser(w, r)
}

// handleGetRuleWarnings returns the user's distances, null where none is set.
func (h *Handler) handleGetRuleWarnings(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireRuleWarnings(w, r)
	if !ok {
		return
	}
	d, err := h.ruleWarnings.GetRuleWarningDistances(r.Context(), au.ID)
	if err != nil {
		slog.Error("get rule warning distances", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to read the distances")
		return
	}
	writeOK(w, d)
}

// handleSetRuleWarnings sets both of the user's distances: one that is null, or
// left out, warns of nothing.
func (h *Handler) handleSetRuleWarnings(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireRuleWarnings(w, r)
	if !ok {
		return
	}
	var d domain.RuleWarningDistances
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12))
	body.DisallowUnknownFields()
	if err := body.Decode(&d); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body",
			`give "funding_apr_pct" and "spread_pct" as decimal numbers or null`)
		return
	}
	if err := d.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_distances", err.Error())
		return
	}
	if err := h.ruleWarnings.SetRuleWarningDistances(r.Context(), au.ID, d); err != nil {
		slog.Error("set rule warning distances", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to store the distances")
		return
	}
	writeOK(w, d)
}
