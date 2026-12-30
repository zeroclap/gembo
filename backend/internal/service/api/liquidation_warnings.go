package api

// The levels at which a user is told that a leg is close to liquidation (issue
// #360). position-manager's risk watcher reads them; these routes show and set
// those of the signed-in user alone.

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// WithLiquidationLevelStore sets the store behind the liquidation warning routes.
func WithLiquidationLevelStore(s store.LiquidationLevelStore) HandlerOption {
	return func(h *Handler) { h.liquidationLevels = s }
}

// setLiquidationWarningsRequest sets both levels, decimal strings in percent.
type setLiquidationWarningsRequest struct {
	WarnPct   string `json:"warn_pct"`
	UrgentPct string `json:"urgent_pct"`
}

func (h *Handler) requireLiquidationLevels(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	if h.liquidationLevels == nil {
		writeErr(w, http.StatusServiceUnavailable, "liquidation_warnings_unavailable",
			"liquidation warnings require a configured database")
		return authUser{}, false
	}
	return h.currentAuthUser(w, r)
}

// handleGetLiquidationWarnings returns the user's levels, or those everyone
// starts with, marked as such.
func (h *Handler) handleGetLiquidationWarnings(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireLiquidationLevels(w, r)
	if !ok {
		return
	}
	levels, err := h.liquidationLevels.GetLiquidationLevels(r.Context(), au.ID)
	if err != nil {
		slog.Error("get liquidation levels", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to read the levels")
		return
	}
	out := domain.LiquidationLevelSettings{LiquidationLevels: domain.DefaultLiquidationLevels(), Default: true}
	if levels != nil {
		out = domain.LiquidationLevelSettings{LiquidationLevels: *levels}
	}
	writeOK(w, out)
}

// handleSetLiquidationWarnings sets the user's levels.
func (h *Handler) handleSetLiquidationWarnings(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireLiquidationLevels(w, r)
	if !ok {
		return
	}
	var req setLiquidationWarningsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	warn, warnErr := decimal.NewFromString(req.WarnPct)
	urgent, urgentErr := decimal.NewFromString(req.UrgentPct)
	if warnErr != nil || urgentErr != nil {
		writeErr(w, http.StatusBadRequest, "invalid_levels", `give "warn_pct" and "urgent_pct" as decimal numbers, in percent`)
		return
	}
	levels := domain.LiquidationLevels{WarnPct: warn, UrgentPct: urgent}
	if err := levels.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_levels", err.Error())
		return
	}
	if err := h.liquidationLevels.SetLiquidationLevels(r.Context(), au.ID, levels); err != nil {
		slog.Error("set liquidation levels", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to store the levels")
		return
	}
	writeOK(w, domain.LiquidationLevelSettings{LiquidationLevels: levels})
}
