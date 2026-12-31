package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	"github.com/zeroclap/gembo/internal/store"
)

var exchangePassphraseRequired = map[string]bool{
	"aster":       false,
	"binance":     false,
	"bybit":       false,
	"gate":        false,
	"hyperliquid": false,
	"okx":         true,
	"whitebit":    false,
}

// walletCredentialChecks are for the venues whose credential is two wallets.
var walletCredentialChecks = map[string]func(account, agentKey string) error{
	"aster":       aster.CheckCredential,
	"hyperliquid": hyperliquid.CheckCredential,
}

// keyMask stands for the hidden part of an api_key. No venue issues a key with
// an asterisk, so a request holding one is never taken as a new key.
const keyMask = "********"

// exchangeCredentialView is a credential as the API serves it. A secret goes in
// and never comes out: there is no field for api_secret or passphrase, and
// api_key is masked.
type exchangeCredentialView struct {
	ID         string    `json:"id"`
	UserID     string    `json:"user_id"`
	ExchangeID string    `json:"exchange_id"`
	Title      string    `json:"title"`
	APIKey     string    `json:"api_key"`
	IsDefault  bool      `json:"is_default"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	// VenueAccountID is the account the key belongs to, empty until the venue has
	// named it, and Check the last check of the key, null before the first (issue
	// #374).
	VenueAccountID string           `json:"venue_account_id"`
	Check          *domain.KeyCheck `json:"check"`
}

func viewCredential(c domain.ExchangeCredential) exchangeCredentialView {
	return exchangeCredentialView{
		VenueAccountID: c.VenueAccountID,
		Check:          c.Check,

		ID:         c.ID,
		UserID:     c.UserID,
		ExchangeID: c.ExchangeID,
		Title:      c.Title,
		APIKey:     maskAPIKey(c.APIKey),
		IsDefault:  c.IsDefault,
		CreatedAt:  c.CreatedAt,
		UpdatedAt:  c.UpdatedAt,
	}
}

// maskAPIKey keeps the last four characters, to tell two keys apart, and shows
// nothing of a key too short to spare them.
func maskAPIKey(key string) string {
	r := []rune(key)
	if len(r) < 12 {
		return keyMask
	}
	return keyMask + string(r[len(r)-4:])
}

func (h *Handler) requireUserStore(w http.ResponseWriter) bool {
	if h.userStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "account_unavailable", "account endpoints require a configured database")
		return false
	}
	return true
}

func (h *Handler) currentAuthUser(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	u, ok := userFromContext(r.Context())
	if !ok || u.ID == "" {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "invalid auth context")
		return authUser{}, false
	}
	return u, true
}

func (h *Handler) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	u, err := h.userStore.GetUserByID(r.Context(), au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to load account")
		return
	}
	if u == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "account no longer exists")
		return
	}

	writeOK(w, u)
}

func (h *Handler) handleListExchangeCredentials(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	creds, err := h.userStore.ListExchangeCredentialsByUserID(r.Context(), au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to list credentials")
		return
	}

	views := make([]exchangeCredentialView, 0, len(creds))
	for _, c := range creds {
		views = append(views, viewCredential(c))
	}
	writeOK(w, views)
}

type upsertExchangeCredentialRequest struct {
	ExchangeID string `json:"exchange_id"`
	Title      string `json:"title"`
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase"`
	IsDefault  bool   `json:"is_default"`
	// SameAccount says that a new key is of the same account as the stored one,
	// for a venue that cannot be asked. It never overrides what a venue says.
	SameAccount bool `json:"same_account"`
}

// validateCredentialRequest normalizes req and says what is wrong with it. An
// update passes the stored credential, whose values fill what req leaves out.
func validateCredentialRequest(req upsertExchangeCredentialRequest, stored *domain.ExchangeCredential) (upsertExchangeCredentialRequest, string) {
	req.ExchangeID = strings.ToLower(strings.TrimSpace(req.ExchangeID))
	req.Title = strings.TrimSpace(req.Title)
	req.APIKey = strings.TrimSpace(req.APIKey)
	req.APISecret = strings.TrimSpace(req.APISecret)
	req.Passphrase = strings.TrimSpace(req.Passphrase)
	if stored != nil {
		req = keepStoredValues(req, *stored)
	}

	hasPassphrase, ok := exchangePassphraseRequired[req.ExchangeID]
	if !ok {
		return req, "exchange_id must be one of: aster, binance, bybit, gate, hyperliquid, okx, whitebit"
	}
	if req.Title == "" {
		return req, "title is required"
	}
	if req.APIKey == "" {
		return req, "api_key is required"
	}
	if strings.Contains(req.APIKey, "*") {
		return req, "api_key is masked: send the whole key, or on an update leave it empty"
	}
	if req.APISecret == "" {
		return req, "api_secret is required"
	}
	if hasPassphrase && req.Passphrase == "" {
		return req, "passphrase is required for okx"
	}
	if !hasPassphrase {
		req.Passphrase = ""
	}
	// Aster's and Hyperliquid's pair is two wallets, not a key and its secret:
	// api_key is the main wallet's address and api_secret the API wallet's private
	// key. A wrong one, the main wallet's own key above all, is refused before it
	// is stored.
	if check, ok := walletCredentialChecks[req.ExchangeID]; ok {
		if err := check(req.APIKey, req.APISecret); err != nil {
			return req, err.Error()
		}
	}

	return req, ""
}

// keepStoredValues fills the fields an update leaves empty, and an api_key sent
// back as it was served, from the stored credential. Another exchange or another
// key takes nothing over: its secret and passphrase have to be sent with it.
func keepStoredValues(req upsertExchangeCredentialRequest, stored domain.ExchangeCredential) upsertExchangeCredentialRequest {
	if req.ExchangeID != stored.ExchangeID {
		return req
	}
	if req.APIKey != "" && req.APIKey != stored.APIKey && req.APIKey != maskAPIKey(stored.APIKey) {
		return req
	}
	req.APIKey = stored.APIKey
	if req.APISecret == "" {
		req.APISecret = stored.APISecret
	}
	if req.Passphrase == "" {
		req.Passphrase = stored.Passphrase
	}
	return req
}

func (h *Handler) handleCreateExchangeCredential(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	var req upsertExchangeCredentialRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "request body must be valid JSON")
		return
	}

	normalized, msg := validateCredentialRequest(req, nil)
	if msg != "" {
		writeErr(w, http.StatusBadRequest, "invalid_credential", msg)
		return
	}

	cred := &domain.ExchangeCredential{
		UserID:     au.ID,
		ExchangeID: normalized.ExchangeID,
		Title:      normalized.Title,
		APIKey:     normalized.APIKey,
		APISecret:  normalized.APISecret,
		Passphrase: normalized.Passphrase,
		IsDefault:  normalized.IsDefault,
	}
	if h.refuseTransferKeyAsTradingKey(w, r.Context(), au.ID, cred.APIKey) {
		return
	}
	if err := h.checkNewCredential(r.Context(), cred); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to check credential")
		return
	}

	if err := h.userStore.CreateExchangeCredential(r.Context(), cred); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to create credential")
		return
	}

	writeData(w, http.StatusCreated, viewCredential(*cred))
}

func (h *Handler) handleUpdateExchangeCredential(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	credentialID := strings.TrimSpace(r.PathValue("id"))
	if credentialID == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "credential id is required")
		return
	}

	var req upsertExchangeCredentialRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "request body must be valid JSON")
		return
	}

	stored, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, credentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to load credential")
		return
	}
	if stored == nil {
		writeErr(w, http.StatusNotFound, "not_found", "credential not found")
		return
	}

	// Positions, ledgers and snapshots refer to the credential as an account at its
	// exchange: another exchange's is another credential.
	if venue := strings.ToLower(strings.TrimSpace(req.ExchangeID)); venue != stored.ExchangeID {
		writeErr(w, http.StatusBadRequest, "exchange_change_refused",
			"a stored credential stays with its exchange, "+stored.ExchangeID+": add another credential for another exchange")
		return
	}

	normalized, msg := validateCredentialRequest(req, stored)
	if msg != "" {
		writeErr(w, http.StatusBadRequest, "invalid_credential", msg)
		return
	}

	cred := &domain.ExchangeCredential{
		ID:         credentialID,
		UserID:     au.ID,
		ExchangeID: normalized.ExchangeID,
		Title:      normalized.Title,
		APIKey:     normalized.APIKey,
		APISecret:  normalized.APISecret,
		Passphrase: normalized.Passphrase,
		IsDefault:  normalized.IsDefault,
	}
	if h.refuseTransferKeyAsTradingKey(w, r.Context(), au.ID, cred.APIKey) {
		return
	}
	refusal, err := h.checkReplacedKey(r.Context(), *stored, cred, req.SameAccount)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to check credential")
		return
	}
	if refusal != nil {
		writeErr(w, refusal.status, refusal.code, refusal.message)
		return
	}

	updated, err := h.userStore.UpdateExchangeCredential(r.Context(), cred)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to update credential")
		return
	}
	if !updated {
		writeErr(w, http.StatusNotFound, "not_found", "credential not found")
		return
	}

	if cred.VenueAccountID == "" {
		cred.VenueAccountID = stored.VenueAccountID
	}
	if cred.Check == nil {
		cred.Check = stored.Check
	}
	writeOK(w, viewCredential(*cred))
}

func (h *Handler) handleDeleteExchangeCredential(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	credentialID := strings.TrimSpace(r.PathValue("id"))
	if credentialID == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "credential id is required")
		return
	}

	deleted, err := h.userStore.DeleteExchangeCredential(r.Context(), au.ID, credentialID)
	if errors.Is(err, store.ErrCredentialInUse) {
		writeErr(w, http.StatusConflict, "credential_in_use",
			"positions refer to this credential, closed ones too, so it cannot be deleted; its key can be changed")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to delete credential")
		return
	}
	if !deleted {
		writeErr(w, http.StatusNotFound, "not_found", "credential not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
