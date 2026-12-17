package api

import (
	"context"
	"net/http"
	"sort"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage/recommend"
)

// arbitrageFor returns the opportunity to go long (for a spread, to buy) on one
// exchange and short (sell) on another, or nil when there is none. The store
// keeps one opportunity for two exchanges, in the direction that pays, so one for
// the opposite trade is not it (issue #139).
func (h *Handler) arbitrageFor(ctx context.Context, arbType domain.ArbitrageType, symbol, long, short string) (*domain.Arbitrage, error) {
	arb, err := h.store.GetArbitrage(ctx, arbType, symbol, long, short)
	if err != nil || arb == nil {
		return nil, err
	}
	if l, s := arb.Direction(); l != long || s != short {
		return nil, nil
	}
	return arb, nil
}

// listOpportunities reads the stored opportunities of one strategy. A request
// that names a symbol (?symbol=BTC/USDT:USDT, spelled as the replies spell it)
// gets that symbol's opportunities only: one pair is a few rows of its symbol,
// and a client that looks one up must not have to read the opportunity of every
// pair of every venue (issue #203). ok is false when the reply has been written.
func (h *Handler) listOpportunities(w http.ResponseWriter, r *http.Request, arbType domain.ArbitrageType) (arbs []domain.Arbitrage, ok bool) {
	q := r.URL.Query()
	named := q.Has("symbol")
	symbol := q.Get("symbol")
	if named && symbol == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "symbol must not be empty: leave it out to list every symbol")
		return nil, false
	}

	all, err := h.store.ListArbitrage(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return nil, false
	}

	arbs = make([]domain.Arbitrage, 0, len(all))
	for _, a := range all {
		if a.Type == arbType && (!named || a.Symbol == symbol) {
			arbs = append(arbs, a)
		}
	}
	return arbs, true
}

// handleListFundingArbitrage returns the pre-computed funding rate arbitrage
// opportunities, sorted by APR descending: all of them, or those of the symbol
// the request names.
func (h *Handler) handleListFundingArbitrage(w http.ResponseWriter, r *http.Request) {
	arbs, ok := h.listOpportunities(w, r, domain.ArbitrageTypeFunding)
	if !ok {
		return
	}

	// Sort by APR descending (highest opportunity first).
	sort.Slice(arbs, func(i, j int) bool {
		if arbs[i].Funding == nil || arbs[j].Funding == nil {
			return false
		}
		return arbs[i].Funding.APR.GreaterThan(arbs[j].Funding.APR)
	})

	// Flag recommended opportunities.
	recommend.Default().Annotate(arbs)

	writeOK(w, arbs)
}
