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

// handleListFundingArbitrage returns all pre-computed funding rate arbitrage
// opportunities, sorted by APR descending.
func (h *Handler) handleListFundingArbitrage(w http.ResponseWriter, r *http.Request) {
	all, err := h.store.ListArbitrage(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	arbs := make([]domain.Arbitrage, 0, len(all))
	for _, a := range all {
		if a.Type == domain.ArbitrageTypeFunding {
			arbs = append(arbs, a)
		}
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
