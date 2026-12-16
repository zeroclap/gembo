package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
)

// P&L endpoints (issue #69). position-manager records the venue fills and stores
// each position's P&L; these only read what is stored, and compute from it.

// positionPnLResponse is a position's P&L with the fills it was computed from.
type positionPnLResponse struct {
	domain.PositionPnL
	Fills []domain.Fill `json:"fills"`
}

// pnlRecomputeResponse says what a recompute stored.
type pnlRecomputeResponse struct {
	Recomputed int      `json:"recomputed"`
	Incomplete []string `json:"incomplete"`
}

func (h *Handler) requirePnLStore(w http.ResponseWriter) bool {
	if h.positionStore == nil || h.pnlStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "pnl_unavailable", "P&L requires a configured database")
		return false
	}
	return true
}

// computePnL computes a position's P&L from what is stored about it now.
func (h *Handler) computePnL(ctx context.Context, p *domain.Position, orders []domain.ExchangeOrder) (domain.PositionPnL, []domain.Fill, error) {
	fills, err := h.pnlStore.ListFills(ctx, p.UserID, p.ID)
	if err != nil {
		return domain.PositionPnL{}, nil, fmt.Errorf("list fills: %w", err)
	}
	funding, err := h.positionStore.ListFundingPayments(ctx, p.UserID, p.ID)
	if err != nil {
		return domain.PositionPnL{}, nil, fmt.Errorf("list funding payments: %w", err)
	}
	offer, err := h.pnlStore.PositionOffer(ctx, p.UserID, p.ID)
	if err != nil {
		return domain.PositionPnL{}, nil, fmt.Errorf("read offer: %w", err)
	}
	return pnl.Compute(pnl.Input{Position: p, Offer: offer, Orders: orders, Fills: fills, Funding: funding, Now: time.Now()}), fills, nil
}

// handleGetPositionPnL returns one position's P&L, computed now.
func (h *Handler) handleGetPositionPnL(w http.ResponseWriter, r *http.Request) {
	if !h.requirePnLStore(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	p, err := h.positionStore.GetPosition(r.Context(), au.ID, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}
	orders, err := h.positionStore.ListOrdersByPosition(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	report, fills, err := h.computePnL(r.Context(), p, orders)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if fills == nil {
		fills = []domain.Fill{}
	}
	writeOK(w, positionPnLResponse{PositionPnL: report, Fills: fills})
}

// dayRange is the optional from and to of a request, UTC days, both included.
type dayRange struct {
	from, to string    // as given
	start    time.Time // of from; zero without one
	end      time.Time // of the day after to; zero without one
}

// readDays reads from and to, and refuses what is no day or ends before it
// starts.
func readDays(w http.ResponseWriter, r *http.Request) (dayRange, bool) {
	d := dayRange{from: r.URL.Query().Get("from"), to: r.URL.Query().Get("to")}
	for _, day := range []struct {
		value string
		into  *time.Time
	}{{d.from, &d.start}, {d.to, &d.end}} {
		if day.value == "" {
			continue
		}
		at, err := time.Parse(time.DateOnly, day.value)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_day", "from and to must be days like 2006-01-02")
			return dayRange{}, false
		}
		*day.into = at
	}
	if d.from != "" && d.to != "" && d.from > d.to {
		writeErr(w, http.StatusBadRequest, "invalid_day", "from is after to")
		return dayRange{}, false
	}
	if !d.end.IsZero() {
		d.end = d.end.AddDate(0, 0, 1)
	}
	return d, true
}

// handlePnLSummary adds up the stored P&L by UTC day, venue, strategy and close
// reason, with what each offer showed at entry beside what was filled and how
// long positions were held (issue #208). It reads what is stored and computes
// nothing new. from and to are optional days (2006-01-02), both inclusive.
func (h *Handler) handlePnLSummary(w http.ResponseWriter, r *http.Request) {
	if !h.requirePnLStore(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	days, ok := readDays(w, r)
	if !ok {
		return
	}

	reports, err := h.pnlStore.ListPositionPnL(r.Context(), au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	positions, err := h.positionStore.ListPositions(r.Context(), domain.PositionFilter{UserID: au.ID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	summary := pnl.Summarize(reports, positions, days.from, days.to)
	stored := make(map[string]bool, len(reports))
	for _, report := range reports {
		stored[report.PositionID] = true
	}
	for _, p := range positions {
		if p.Status == domain.PositionStatusClosed && !stored[p.ID] {
			summary.NotComputed = append(summary.NotComputed, p.ID)
		}
	}
	writeOK(w, summary)
}

// handleRecomputePnL computes again, from the stored fills and funding
// payments, the P&L of every position that has an order a venue accepted. It
// asks no venue.
func (h *Handler) handleRecomputePnL(w http.ResponseWriter, r *http.Request) {
	if !h.requirePnLStore(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	positions, err := h.positionStore.ListPositions(r.Context(), domain.PositionFilter{UserID: au.ID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := pnlRecomputeResponse{Incomplete: []string{}}
	for i := range positions {
		p := &positions[i]
		orders, err := h.positionStore.ListOrdersByPosition(r.Context(), au.ID, p.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if !pnl.Sent(orders) {
			continue
		}
		report, _, err := h.computePnL(r.Context(), p, orders)
		if err == nil {
			err = h.pnlStore.SavePositionPnL(r.Context(), au.ID, &report)
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", fmt.Sprintf("position %s: %v", p.ID, err))
			return
		}
		out.Recomputed++
		if !report.Complete {
			out.Incomplete = append(out.Incomplete, p.ID)
		}
	}
	writeOK(w, out)
}
