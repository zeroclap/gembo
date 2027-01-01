package marketapi

import (
	"net/http"
	"sort"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/envelope"
)

// TickerRow groups tickers for a single symbol across all venues.
type TickerRow struct {
	Symbol  string       `json:"symbol"`
	Tickers []TickerView `json:"tickers"`
}

// ListAllTickers returns tickers across all venues, grouped by symbol.
func (h *Handlers) ListAllTickers(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()

	// symbol -> []Ticker
	grouped := make(map[string][]TickerView)

	for _, eid := range h.venues {
		tickers, err := h.store.ListTickers(r.Context(), eid)
		if err != nil {
			fail(w, err)
			return
		}
		for _, t := range tickers {
			grouped[t.Symbol] = append(grouped[t.Symbol], h.viewTicker(t, now))
		}
	}

	rows := make([]TickerRow, 0, len(grouped))
	for sym, tickers := range grouped {
		rows = append(rows, TickerRow{Symbol: sym, Tickers: tickers})
	}

	sort.Slice(rows, func(i, j int) bool {
		return rows[i].Symbol < rows[j].Symbol
	})

	envelope.OK(w, rows)
}

// ListTickers returns a snapshot of all tickers of the venue.
func (h *Handlers) ListTickers(w http.ResponseWriter, r *http.Request) {
	exchangeID, ok := h.venue(w, r)
	if !ok {
		return
	}

	tickers, err := h.store.ListTickers(r.Context(), exchangeID)
	if err != nil {
		fail(w, err)
		return
	}
	envelope.OK(w, h.viewTickers(tickers, time.Now().UTC()))
}

// GetTicker returns a single ticker by venue and symbol.
func (h *Handlers) GetTicker(w http.ResponseWriter, r *http.Request) {
	symbol := decodeSymbol(r.PathValue("symbol"))
	exchangeID, ok := h.venue(w, r)
	if !ok {
		return
	}

	t, err := h.store.GetTicker(r.Context(), exchangeID, symbol)
	if err != nil {
		fail(w, err)
		return
	}
	if t == nil {
		envelope.Fail(w, http.StatusNotFound, "not_found", "ticker for "+symbol+" not found")
		return
	}
	envelope.OK(w, h.viewTicker(*t, time.Now().UTC()))
}
