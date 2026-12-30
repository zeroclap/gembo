package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/internal/pkg/reconcile"
)

// P&L against the venues' own ledgers (issue #70). position-manager reads each
// ledger and records each account's equity; these endpoints compare what it
// stored with the P&L computed from the fills. They ask no venue.

const (
	// reconcileDefaultDays is the period of a report that names none: the days a
	// venue's ledger can be read for.
	reconcileDefaultDays = 7
	// ledgerPad widens the span of ledger rows fetched around a position, for a row
	// a venue stamps a little off.
	ledgerPad = time.Hour
)

func (h *Handler) requireLedgerStore(w http.ResponseWriter) bool {
	if h.positionStore == nil || h.pnlStore == nil || h.ledger == nil {
		writeErr(w, http.StatusServiceUnavailable, "ledger_unavailable", "reconciliation requires a configured database")
		return false
	}
	return true
}

// reconcileInput is a position with its P&L computed from what is stored now.
func (h *Handler) reconcileInput(ctx context.Context, p *domain.Position) (reconcile.Input, error) {
	orders, err := h.positionStore.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil {
		return reconcile.Input{}, fmt.Errorf("list orders: %w", err)
	}
	report, fills, err := h.computePnL(ctx, p, orders)
	if err != nil {
		return reconcile.Input{}, err
	}
	return reconcile.Input{Position: p, PnL: report, Orders: orders, Fills: fills}, nil
}

// handleGetPositionReconciliation compares one position's P&L with the ledgers
// of the accounts it traded on.
func (h *Handler) handleGetPositionReconciliation(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerStore(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	p, err := h.positionStore.GetPosition(ctx, au.ID, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}
	in, err := h.reconcileInput(ctx, p)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	// Another position on the same market and account decides whether a funding
	// row can be told to be this one's.
	inputs := []reconcile.Input{in}
	same, err := h.positionStore.ListPositions(ctx, domain.PositionFilter{UserID: au.ID, Symbol: p.Symbol})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	for i := range same {
		o := &same[i]
		sharesAccount := o.LongCredentialID == p.LongCredentialID || o.LongCredentialID == p.ShortCredentialID ||
			o.ShortCredentialID == p.LongCredentialID || o.ShortCredentialID == p.ShortCredentialID
		if o.ID == p.ID || !sharesAccount {
			continue
		}
		other, err := h.reconcileInput(ctx, o)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		inputs = append(inputs, other)
	}

	now := time.Now().UTC()
	var rows []domain.LedgerEntry
	if from, to, traded := reconcile.Window(in, now); traded {
		rows, err = h.ledger.ListLedgerEntries(ctx, au.ID, []string{p.LongCredentialID, p.ShortCredentialID},
			from.Add(-ledgerPad), to.Add(ledgerPad))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
	}
	coverage, err := h.ledger.ListLedgerCoverage(ctx, au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	m := reconcile.Match(inputs, rows, now)
	writeOK(w, reconcile.Position(in, m.ByPosition[p.ID], coverage, m.Shared[p.ID], now))
}

// reconcilePeriod reads the days a request names: from and to, both inclusive and
// optional. A request that names neither covers the last week.
func reconcilePeriod(from, to string, now time.Time) (start, end time.Time, fromDay, toDay string, err error) {
	today := now.UTC().Truncate(24 * time.Hour)
	last := today
	if to != "" {
		if last, err = time.Parse(time.DateOnly, to); err != nil {
			return start, end, "", "", fmt.Errorf("to must be a day like 2006-01-02")
		}
	}
	first := last.AddDate(0, 0, -(reconcileDefaultDays - 1))
	if from != "" {
		if first, err = time.Parse(time.DateOnly, from); err != nil {
			return start, end, "", "", fmt.Errorf("from must be a day like 2006-01-02")
		}
	}
	if first.After(last) {
		return start, end, "", "", fmt.Errorf("from is after to")
	}
	return first, last.AddDate(0, 0, 1), first.Format(time.DateOnly), last.Format(time.DateOnly), nil
}

// handlePnLReconciliation compares, over a period, every position closed in it
// with its ledger, and every account's equity change with what the positions
// earned on it.
func (h *Handler) handlePnLReconciliation(w http.ResponseWriter, r *http.Request) {
	if !h.requireLedgerStore(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	now := time.Now().UTC()

	start, end, fromDay, toDay, err := reconcilePeriod(r.URL.Query().Get("from"), r.URL.Query().Get("to"), now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_day", err.Error())
		return
	}

	positions, err := h.positionStore.ListPositions(ctx, domain.PositionFilter{UserID: au.ID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	var inputs []reconcile.Input
	spanFrom := start
	for i := range positions {
		p := &positions[i]
		in, err := h.reconcileInput(ctx, p)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", fmt.Sprintf("position %s: %v", p.ID, err))
			return
		}
		if !pnl.Sent(in.Orders) {
			continue
		}
		inputs = append(inputs, in)
		// A position closed in the period may have opened long before it.
		if from, _, traded := reconcile.Window(in, now); traded && from.Before(spanFrom) {
			spanFrom = from
		}
	}

	rows, err := h.ledger.ListLedgerEntries(ctx, au.ID, nil, spanFrom.Add(-ledgerPad), end.Add(ledgerPad))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	snapshots, err := h.ledger.ListEquitySnapshots(ctx, au.ID, start, end)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	coverage, err := h.ledger.ListLedgerCoverage(ctx, au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	movements, err := h.movementsByCredential(ctx, au.ID, start.Add(-ledgerPad), end.Add(ledgerPad))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	report := reconcile.Period(reconcile.PeriodInput{
		From: start, To: end, Inputs: inputs, Entries: rows, Snapshots: snapshots, Coverage: coverage, Movements: movements,
	}, now)
	report.From, report.To = fromDay, toDay
	writeOK(w, report)
}

// movementsByCredential is what the venues list as deposited, withdrawn and
// transferred, by the credential whose account it is of. Two credentials of one
// account both get it: each has a ledger of its own.
func (h *Handler) movementsByCredential(ctx context.Context, userID string, from, to time.Time) (map[string][]domain.Movement, error) {
	if h.venueAccounts == nil || h.userStore == nil {
		return nil, nil
	}
	creds, err := h.userStore.ListExchangeCredentialsByUserID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list credentials: %w", err)
	}
	all, err := h.venueAccounts.ListMovements(ctx, userID, domain.MovementFilter{From: from, To: to})
	if err != nil {
		return nil, fmt.Errorf("list movements: %w", err)
	}
	byAccount := map[string][]domain.Movement{}
	for _, m := range all {
		byAccount[m.AccountID] = append(byAccount[m.AccountID], m)
	}
	out := map[string][]domain.Movement{}
	for _, c := range creds {
		if c.VenueAccountID != "" {
			out[c.ID] = byAccount[c.VenueAccountID]
		}
	}
	return out, nil
}
