package api

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
)

// arbitrageFor returns the opportunity to go long (for a spread, to buy) on one
// exchange and short (sell) on another, or nil when there is none, as the
// simulations read it (marketapi.ArbitrageFor).
func (h *Handler) arbitrageFor(ctx context.Context, arbType domain.ArbitrageType, symbol, long, short string) (*domain.Arbitrage, error) {
	return marketapi.ArbitrageFor(ctx, h.store, arbType, symbol, long, short)
}
