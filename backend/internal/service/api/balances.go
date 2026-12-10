package api

import (
	"cmp"
	"net/http"
	"slices"

	"github.com/zeroclap/gembo/internal/domain"
)

// handleListAllBalances returns balances across all exchanges.
func (h *Handler) handleListAllBalances(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	h.writeBalances(w, r, au.ID, h.registry.IDs()...)
}

// handleListBalances returns all balances for a specific exchange.
func (h *Handler) handleListBalances(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	exchangeID := r.PathValue("exchange")
	if _, err := h.registry.Get(exchangeID); err != nil {
		writeErr(w, http.StatusNotFound, "not_found",
			"exchange "+exchangeID+" not found")
		return
	}

	h.writeBalances(w, r, au.ID, exchangeID)
}

// writeBalances answers with what the user's credentials hold on the exchanges,
// ordered by exchange, currency and credential.
//
// A stored balance is served only while its credential is stored and is still
// for that exchange (issue #154). This is decided here rather than by deleting
// balances when a credential is removed: account-data-collector can store one
// for a few seconds after that.
func (h *Handler) writeBalances(w http.ResponseWriter, r *http.Request, userID string, exchangeIDs ...string) {
	creds, err := h.userStore.ListExchangeCredentialsByUserID(r.Context(), userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", "failed to list credentials")
		return
	}
	exchangeOf := make(map[string]string, len(creds)) // by credential id
	for _, c := range creds {
		exchangeOf[c.ID] = c.ExchangeID
	}

	balances := make([]domain.Balance, 0)
	for _, exchangeID := range exchangeIDs {
		stored, err := h.store.ListBalances(r.Context(), userID, exchangeID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		for _, b := range stored {
			if exchangeOf[b.CredentialID] == exchangeID {
				balances = append(balances, b)
			}
		}
	}

	slices.SortFunc(balances, func(a, b domain.Balance) int {
		return cmp.Or(
			cmp.Compare(a.ExchangeID, b.ExchangeID),
			cmp.Compare(a.Currency, b.Currency),
			cmp.Compare(a.CredentialID, b.CredentialID),
		)
	})

	writeOK(w, balances)
}
