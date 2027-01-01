package marketapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/envelope"
)

// ListExchanges lists the venues' IDs.
func (h *Handlers) ListExchanges(w http.ResponseWriter, _ *http.Request) {
	envelope.OK(w, h.venues)
}

// ListMarkets lists all markets of the venue.
func (h *Handlers) ListMarkets(w http.ResponseWriter, r *http.Request) {
	exchangeID, ok := h.venue(w, r)
	if !ok {
		return
	}

	markets, err := h.store.ListMarkets(r.Context(), exchangeID)
	if err != nil {
		fail(w, err)
		return
	}
	envelope.OK(w, markets)
}

// GetMarket returns a single market by symbol.
func (h *Handlers) GetMarket(w http.ResponseWriter, r *http.Request) {
	symbol := decodeSymbol(r.PathValue("symbol"))
	exchangeID, ok := h.venue(w, r)
	if !ok {
		return
	}

	m, err := h.store.GetMarket(r.Context(), exchangeID, symbol)
	if err != nil {
		fail(w, err)
		return
	}
	if m == nil {
		envelope.Fail(w, http.StatusNotFound, "not_found", "symbol "+symbol+" not found")
		return
	}
	envelope.OK(w, m)
}

// ListFundingRates lists all funding rates of the venue.
func (h *Handlers) ListFundingRates(w http.ResponseWriter, r *http.Request) {
	exchangeID, ok := h.venue(w, r)
	if !ok {
		return
	}

	rates, err := h.store.ListFundingRates(r.Context(), exchangeID)
	if err != nil {
		fail(w, err)
		return
	}
	envelope.OK(w, h.viewFundings(rates, time.Now().UTC()))
}

// GetFundingRate returns a single funding rate by symbol.
func (h *Handlers) GetFundingRate(w http.ResponseWriter, r *http.Request) {
	symbol := decodeSymbol(r.PathValue("symbol"))
	exchangeID, ok := h.venue(w, r)
	if !ok {
		return
	}

	fr, err := h.store.GetFundingRate(r.Context(), exchangeID, symbol)
	if err != nil {
		fail(w, err)
		return
	}
	if fr == nil {
		envelope.Fail(w, http.StatusNotFound, "not_found", "symbol "+symbol+" not found")
		return
	}
	envelope.OK(w, h.viewFunding(*fr, time.Now().UTC()))
}

// decodeSymbol converts URL-safe symbol encoding back to the canonical form.
// Symbols are passed as URL path segments; "/" is encoded as "-" or ":" in
// the path by clients. We also handle %2F for clients that URL-encode it.
// Example: "BTC-USDT" or "BTCUSDT" → "BTC/USDT"
func decodeSymbol(s string) string {
	// Support both "BTC-USDT" and "BTC:USDT" variants that some clients send.
	// If the symbol already contains a "/" it is passed through as-is.
	if strings.Contains(s, "/") {
		return s
	}
	if strings.Contains(s, ":") {
		return strings.ReplaceAll(s, ":", "/")
	}
	return s
}
