package api

// Each position's opt-in to automatic margin top-up (issue #377, phase 3 of
// #348). These routes only record what the user asked for: position-manager
// alone adds margin, and only while its margin_topup path is on.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/pkg/margintopup"
	"github.com/zeroclap/gembo/internal/store"
)

// WithMarginTopUpStore sets the store behind the automatic top-up routes.
func WithMarginTopUpStore(s store.MarginTopUpSettingsStore) HandlerOption {
	return func(h *Handler) { h.marginTopUps = s }
}

// setMarginTopUpRequest switches automatic top-up on for a position, or changes
// it. A level that is not given is kept, or the default for the leverage.
type setMarginTopUpRequest struct {
	TriggerPct string `json:"trigger_pct,omitempty"` // decimal string, percent
	TargetPct  string `json:"target_pct,omitempty"`
	// AfterUnknown names the legs' transfers that may or may not have been made:
	// the operator has looked at the venue and lets top-ups go on.
	AfterUnknown []string `json:"after_unknown,omitempty"`
	// AcceptMet is that the user knows a leg is under the trigger already, so
	// that margin is added at once.
	AcceptMet bool `json:"accept_met,omitempty"`
}

func (h *Handler) requireMarginTopUps(w http.ResponseWriter) bool {
	if h.marginTopUps == nil {
		writeErr(w, http.StatusServiceUnavailable, "margin_top_up_unavailable",
			"automatic margin top-up requires a configured database")
		return false
	}
	return true
}

// marginTopUpSettings is a position's opt-in as it is served: what is stored,
// and what is said of each leg.
func (h *Handler) marginTopUpSettings(r *http.Request, p *domain.Position, m *domain.MarginTopUp) (
	domain.MarginTopUpSettings, error) {
	out := domain.MarginTopUpSettings{PositionID: p.ID}
	var states []domain.MarginTopUpState
	if m != nil {
		out.Enabled, out.SetAt = true, &m.SetAt
		out.TriggerPct, out.TargetPct = decimal.NewNullDecimal(m.TriggerPct), decimal.NewNullDecimal(m.TargetPct)
		var err error
		if states, err = h.marginTopUps.ListMarginTopUpStates(r.Context(), []string{p.ID}); err != nil {
			return out, err
		}
	}
	for _, side := range []string{"long", "short"} {
		leg := marginrisk.LegOf(p, side)
		l := domain.MarginTopUpLeg{Leg: side, ExchangeID: leg.ExchangeID, Covered: leg.Held.BaseQty.IsPositive()}
		if leg.Cross() {
			l.Covered, l.Reason = false, domain.TopUpCrossMargin
		}
		for _, s := range states {
			if s.Leg == side && l.Covered {
				l.Reason = s.Reason
			}
		}
		if l.Reason != "" {
			l.Why = l.Reason.Words()
		}
		out.Legs = append(out.Legs, l)
	}
	return out, nil
}

// handleGetMarginTopUp says whether a position is topped up automatically.
func (h *Handler) handleGetMarginTopUp(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginTopUps(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	m, err := h.marginTopUps.GetMarginTopUp(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out, err := h.marginTopUpSettings(r, p, m)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, out)
}

// handleSetMarginTopUp switches automatic top-up on for an open position, or
// changes its levels.
func (h *Handler) handleSetMarginTopUp(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginTopUps(w) || !h.requireMarginStore(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		writeErr(w, http.StatusConflict, "invalid_status",
			"position must be 'open' or 'partially_open' to be topped up, current: "+string(p.Status))
		return
	}
	var req setMarginTopUpRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
	if err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	current, err := h.marginTopUps.GetMarginTopUp(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	m := domain.MarginTopUp{PositionID: p.ID, UserID: au.ID}
	m.TriggerPct, m.TargetPct = margintopup.Defaults(p.Leverage)
	if current != nil {
		m.TriggerPct, m.TargetPct = current.TriggerPct, current.TargetPct
	}
	for _, level := range []struct {
		given string
		name  string
		into  *decimal.Decimal
	}{{req.TriggerPct, "trigger_pct", &m.TriggerPct}, {req.TargetPct, "target_pct", &m.TargetPct}} {
		if level.given == "" {
			continue
		}
		if *level.into, err = decimal.NewFromString(level.given); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_levels", level.name+" must be a decimal number, in percent")
			return
		}
	}
	if err := margintopup.Validate(m.TriggerPct, m.TargetPct); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_levels", err.Error())
		return
	}
	// A leg is topped up before its position is closed (margin_close.go).
	if h.marginCloses != nil {
		closing, err := h.marginCloses.GetMarginClose(r.Context(), au.ID, p.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if closing != nil && !m.TriggerPct.GreaterThan(closing.ClosePct) {
			writeErr(w, http.StatusBadRequest, "invalid_levels", fmt.Sprintf(
				"trigger_pct must be over the level that closes the position, %s%%: a leg is topped up before "+
					"the position is closed", closing.ClosePct))
			return
		}
	}

	var covered []marginrisk.PositionLeg
	for _, side := range []string{"long", "short"} {
		if leg := marginrisk.LegOf(p, side); leg.Held.BaseQty.IsPositive() && !leg.Cross() {
			covered = append(covered, leg)
		}
	}
	if len(covered) == 0 {
		writeErr(w, http.StatusConflict, "cross_margin",
			"neither leg takes margin of its own: a leg on cross margin is topped up with funds of the account")
		return
	}

	transfers, err := h.marginStore.ListMarginTransfers(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	for _, leg := range covered {
		unknown := domain.UnresolvedTransfer(transfers, leg.Side)
		if unknown != nil && !slices.Contains(req.AfterUnknown, unknown.ID) {
			writeErr(w, http.StatusConflict, "margin_transfer_unknown", fmt.Sprintf(
				"the transfer of %s %s asked for on the %s leg at %s may or may not have been made: check the venue, "+
					"then ask again naming it in after_unknown (%s)",
				unknown.Amount, unknown.Coin, unknown.Leg, unknown.RequestedAt.UTC().Format(time.RFC3339), unknown.ID))
			return
		}
	}

	if !req.AcceptMet {
		now := time.Now().UTC()
		for _, leg := range covered {
			if t, err := h.store.GetTicker(r.Context(), leg.ExchangeID, p.Symbol); err == nil && t != nil &&
				t.CheckUsable(now, h.quality) == nil {
				leg.Quoted(t)
			}
			risk := marginrisk.Judge(leg.Leg, now)
			if risk.Unknown != "" || risk.DistancePct.Decimal.GreaterThanOrEqual(m.TriggerPct) {
				continue
			}
			msg := fmt.Sprintf("the %s leg is %s%% from liquidation, under the trigger of %s%%: margin would be added at once",
				leg.Side, risk.DistancePct.Decimal, m.TriggerPct)
			if need, err := marginrisk.Needed(leg.Leg, leg.Held, m.TargetPct); err == nil {
				msg += fmt.Sprintf(", about %s to reach %s%% before the caps", need, m.TargetPct)
			}
			writeErr(w, http.StatusConflict, "trigger_met", msg+": ask again with accept_met to go ahead")
			return
		}
	}

	if err := h.marginTopUps.SetMarginTopUp(r.Context(), &m); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	h.recordEvents(r.Context(), dealevent.New(p, domain.EventMarginTopUpSet, operatorActor(r, au),
		domain.MarginTopUpEvent{Enabled: true, TriggerPct: decimal.NewNullDecimal(m.TriggerPct),
			TargetPct: decimal.NewNullDecimal(m.TargetPct)}))
	out, err := h.marginTopUpSettings(r, p, &m)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, out)
}

// handleDeleteMarginTopUp switches automatic top-up off. What was sent already
// is carried out.
func (h *Handler) handleDeleteMarginTopUp(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginTopUps(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	was, err := h.marginTopUps.DeleteMarginTopUp(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if was {
		h.recordEvents(r.Context(), dealevent.New(p, domain.EventMarginTopUpSet, operatorActor(r, au),
			domain.MarginTopUpEvent{}))
	}
	out, err := h.marginTopUpSettings(r, p, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, out)
}
