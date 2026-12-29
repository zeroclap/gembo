package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// The routes of margin transfers (issue #352). The API stores a transfer and
// asks position-manager, which alone sends it.

type transferMarginRequest struct {
	Leg    string `json:"leg"`    // "long" or "short"
	Amount string `json:"amount"` // decimal string, in the coin the leg settles in; positive
	// AfterUnknown names the leg's transfer that may or may not have been made,
	// when there is one: the operator has looked at the venue and adds again.
	AfterUnknown string `json:"after_unknown,omitempty"`
}

// marginAccepted answers a transfer that was asked for: the position, which is
// unchanged, and the transfer to follow.
type marginAccepted struct {
	domain.Position
	MarginTransfer domain.MarginTransfer `json:"margin_transfer"`
}

// WithMarginTransferStore sets the store behind the margin routes.
func WithMarginTransferStore(s store.MarginTransferStore) HandlerOption {
	return func(h *Handler) { h.marginStore = s }
}

func (h *Handler) requireMarginStore(w http.ResponseWriter) bool {
	if h.marginStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "margin_unavailable",
			"margin transfers require a configured database")
		return false
	}
	return true
}

// marginPosition is the caller's position of the request, or writes why not.
func (h *Handler) marginPosition(w http.ResponseWriter, r *http.Request) (*domain.Position, authUser, bool) {
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return nil, authUser{}, false
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return nil, au, false
	}
	p, err := h.positionStore.GetPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return nil, au, false
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return nil, au, false
	}
	return p, au, true
}

// handleListMarginTransfers lists a position's margin transfers, newest first.
func (h *Handler) handleListMarginTransfers(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireMarginStore(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}
	transfers, err := h.marginStore.ListMarginTransfers(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if transfers == nil {
		transfers = []domain.MarginTransfer{}
	}
	writeOK(w, transfers)
}

// handleTransferMargin asks for isolated margin to be added to one leg of an
// open position. Margin is never removed, and a leg on cross margin takes none.
func (h *Handler) handleTransferMargin(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) || !h.requireUserStore(w) || !h.requireMarginStore(w) {
		return
	}
	p, au, ok := h.marginPosition(w, r)
	if !ok {
		return
	}

	// Only open or partially-open positions can have margin added.
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		writeErr(w, http.StatusConflict, "invalid_status",
			"position must be 'open' or 'partially_open' to adjust margin, current: "+string(p.Status))
		return
	}

	var req transferMarginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if req.Leg != "long" && req.Leg != "short" {
		writeErr(w, http.StatusBadRequest, "invalid_leg", "leg must be 'long' or 'short'")
		return
	}
	amount, err := decimal.NewFromString(req.Amount)
	if err != nil || !amount.IsPositive() {
		writeErr(w, http.StatusBadRequest, "invalid_amount",
			"amount must be a positive decimal number: margin is only added, since removing it raises the leverage")
		return
	}

	exchangeID, credentialID, mode := p.LongExchangeID, p.LongCredentialID, p.LongMarginMode
	if req.Leg == "short" {
		exchangeID, credentialID, mode = p.ShortExchangeID, p.ShortCredentialID, p.ShortMarginMode
	}
	// WhiteBIT has cross margin alone.
	if mode == "cross" || exchangeID == "whitebit" {
		writeErr(w, http.StatusConflict, "cross_margin", fmt.Sprintf(
			"the %s leg, on %s, is on cross margin: margin cannot be added to one position, only funds to the account",
			req.Leg, exchangeID))
		return
	}

	cred, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, credentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to resolve credential")
		return
	}
	if cred == nil {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "credential not found for this user")
		return
	}
	if cred.ExchangeID != exchangeID {
		writeErr(w, http.StatusBadRequest, "invalid_credential_exchange", "credential exchange does not match position leg exchange")
		return
	}

	transfers, err := h.marginStore.ListMarginTransfers(r.Context(), au.ID, p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if unknown := unknownTransfer(transfers, req.Leg); unknown != nil && unknown.ID != req.AfterUnknown {
		writeErr(w, http.StatusConflict, "margin_transfer_unknown", fmt.Sprintf(
			"the transfer of %s %s asked for on the %s leg at %s may or may not have been made: check the venue, then add again naming it in after_unknown (%s)",
			unknown.Amount, unknown.Coin, unknown.Leg, unknown.RequestedAt.UTC().Format(time.RFC3339), unknown.ID))
		return
	}

	transfer := domain.MarginTransfer{
		UserID: au.ID, PositionID: p.ID, Leg: req.Leg, ExchangeID: exchangeID, CredentialID: credentialID,
		Coin: pnl.SettleCurrency(exchangeID, p.Symbol), Amount: amount,
	}
	err = h.marginStore.CreateMarginTransfer(r.Context(), &transfer)
	if errors.Is(err, store.ErrMarginTransferInFlight) {
		writeErr(w, http.StatusConflict, "margin_transfer_in_flight",
			"a margin transfer on the "+req.Leg+" leg has not ended: see it before you add again")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	payload, err := json.Marshal(domain.PositionMarginSignal{PositionID: p.ID, TransferID: transfer.ID})
	if err == nil {
		err = h.askPositionManager(r.Context(), rediskey.UserPositionMargin(au.ID), payload)
	}
	if err != nil {
		h.dropMarginTransfer(r.Context(), transfer, err.Error())
		writePositionManagerUnavailable(w, err.Error())
		return
	}
	h.recordEvents(r.Context(), dealevent.New(p, domain.EventMarginRequest, operatorActor(r, au),
		domain.MarginEvent{TransferID: transfer.ID, Leg: req.Leg, Amount: amount}))
	writeAccepted(w, marginAccepted{Position: *p, MarginTransfer: transfer})
}

// unknownTransfer is the leg's transfer that may or may not have been made, when
// nothing that was made has been asked for since: the newest that did not fail.
func unknownTransfer(transfers []domain.MarginTransfer, leg string) *domain.MarginTransfer {
	for i := range transfers {
		t := &transfers[i] // newest first
		if t.Leg != leg || t.State == domain.MarginTransferFailed {
			continue
		}
		if t.State == domain.MarginTransferUnknown {
			return t
		}
		return nil
	}
	return nil
}

// dropMarginTransfer ends a transfer that position-manager could not be asked
// for. Should the request have reached it after all, only one of the two ends
// the transfer: it claims a transfer that is still requested.
func (h *Handler) dropMarginTransfer(ctx context.Context, t domain.MarginTransfer, why string) {
	now := time.Now().UTC()
	t.State, t.Error, t.FinishedAt = domain.MarginTransferFailed, domain.MarginNotSentPrefix+why, &now
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventWriteTimeout)
	defer cancel()
	if _, err := h.marginStore.FinishMarginTransfer(ctx, &t); err != nil {
		slog.Error("record a margin transfer that was not asked for",
			"position_id", t.PositionID, "transfer_id", t.ID, "error", err)
	}
}
