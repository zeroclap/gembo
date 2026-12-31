package api

// Each position's opt-in to being closed before a venue takes one of its legs
// (issue #379, phase 4 of #348). These routes only record what the user asked
// for: position-manager alone closes, and only while its margin_close path is
// on.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/marginclose"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/store"
)

// WithMarginCloseStore sets the store behind the closing in time routes.
func WithMarginCloseStore(s store.MarginCloseSettingsStore) HandlerOption {
	return func(h *Handler) { h.marginCloses = s }
}

// setMarginCloseRequest switches closing in time on for a position, or changes
// it.
type setMarginCloseRequest struct {
	// ClosePct is the distance to liquidation, in percent, at or under which the
	// position is closed: a decimal string. Not given, it is kept, or the
	// default for the leverage.
	ClosePct string `json:"close_pct,omitempty"`
	// AcceptMet is that the user knows a leg is at the level already, so that the
	// position is closed at once.
	AcceptMet bool `json:"accept_met,omitempty"`
}

func (h *Handler) requireMarginCloses(w http.ResponseWriter) bool {
	if h.marginCloses == nil {
		writeErr(w, http.StatusServiceUnavailable, "margin_close_unavailable",
			"closing in time requires a configured database")
		return false
	}
	return true
}

// marginCloseSettings is a position's opt-in as it is served.
func marginCloseSettings(p *domain.Position, m *domain.MarginClose) domain.MarginCloseSettings {
	out := domain.MarginCloseSettings{PositionID: p.ID}
	if m != nil {
		out.Enabled, out.SetAt = true, &m.SetAt
		out.ClosePct = decimal.NewNullDecimal(m.ClosePct)
	}
	return out
}

// handleGetMarginClose says whether a position is closed before a leg is taken.
func (h *Handler) handleGetMarginClose(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginCloses(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	m, err := h.marginCloses.GetMarginClose(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, marginCloseSettings(p, m))
}

// handleSetMarginClose switches closing in time on for an open position, or
// changes its level.
func (h *Handler) handleSetMarginClose(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginCloses(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		writeErr(w, http.StatusConflict, "invalid_status",
			"position must be 'open' or 'partially_open' to be closed in time, current: "+string(p.Status))
		return
	}
	var req setMarginCloseRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
	if err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	var legs []marginrisk.PositionLeg
	for _, side := range []string{"long", "short"} {
		if leg := marginrisk.LegOf(p, side); leg.Held.BaseQty.IsPositive() {
			legs = append(legs, leg)
		}
	}
	if len(legs) != 2 {
		writeErr(w, http.StatusConflict, "one_leg",
			"the position does not hold both legs, and one leg is never closed by itself: close it yourself")
		return
	}
	current, err := h.marginCloses.GetMarginClose(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	m := domain.MarginClose{PositionID: p.ID, UserID: au.ID, ClosePct: marginclose.Default(p.Leverage)}
	if current != nil {
		m.ClosePct = current.ClosePct
	}
	if req.ClosePct != "" {
		if m.ClosePct, err = decimal.NewFromString(req.ClosePct); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_levels", "close_pct must be a decimal number, in percent")
			return
		}
	}
	if err := marginclose.Validate(m.ClosePct); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_levels", err.Error())
		return
	}
	// A leg that gets margin is topped up first, and closed only when that was
	// not enough.
	if h.marginTopUps != nil {
		topUp, err := h.marginTopUps.GetMarginTopUp(r.Context(), au.ID, p.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if topUp != nil && !m.ClosePct.LessThan(topUp.TriggerPct) {
			writeErr(w, http.StatusBadRequest, "invalid_levels", fmt.Sprintf(
				"close_pct must be under the trigger of the automatic top-up, %s%%: a leg is topped up before "+
					"the position is closed", topUp.TriggerPct))
			return
		}
	}

	if !req.AcceptMet {
		now := time.Now().UTC()
		for _, leg := range legs {
			if t, err := h.store.GetTicker(r.Context(), leg.ExchangeID, p.Symbol); err == nil && t != nil &&
				t.CheckUsable(now, h.quality) == nil {
				leg.Quoted(t)
			}
			risk := marginrisk.Judge(leg.Leg, now)
			if risk.Unknown != "" || risk.DistancePct.Decimal.GreaterThan(m.ClosePct) {
				continue
			}
			writeErr(w, http.StatusConflict, "close_met", fmt.Sprintf(
				"the %s leg is %s%% from liquidation, at or under %s%%: the position would be closed at once: "+
					"ask again with accept_met to go ahead", leg.Side, risk.DistancePct.Decimal, m.ClosePct))
			return
		}
	}

	if err := h.marginCloses.SetMarginClose(r.Context(), &m); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	h.recordEvents(r.Context(), dealevent.New(p, domain.EventMarginCloseSet, operatorActor(r, au),
		domain.MarginCloseEvent{Enabled: true, ClosePct: decimal.NewNullDecimal(m.ClosePct)}))
	writeOK(w, marginCloseSettings(p, &m))
}

// handleDeleteMarginClose switches closing in time off. A close that was asked
// for already is carried out.
func (h *Handler) handleDeleteMarginClose(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginCloses(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	was, err := h.marginCloses.DeleteMarginClose(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if was {
		h.recordEvents(r.Context(), dealevent.New(p, domain.EventMarginCloseSet, operatorActor(r, au),
			domain.MarginCloseEvent{}))
	}
	writeOK(w, marginCloseSettings(p, nil))
}
