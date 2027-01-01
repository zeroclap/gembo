package api

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/fundinghistory"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
)

// FundingHistoryReader reads what market-data-collector stored of contracts'
// funding history (issue #169). The Redis store implements it.
type FundingHistoryReader = marketapi.FundingHistory

// WithFundingHistory has the funding simulation say what the pair paid over the
// last 24 hours. Without it that is served as not yet backfilled.
func WithFundingHistory(r FundingHistoryReader) HandlerOption {
	return func(h *Handler) { h.paidHistory = r }
}

// paidLegs are both legs of a pair with what is stored of what they paid
// (marketapi.PaidLegs).
func (h *Handler) paidLegs(ctx context.Context, symbol string, long, short domain.ArbitrageLeg) (l, s fundinghistory.Leg, err error) {
	return marketapi.PaidLegs(ctx, h.paidHistory, symbol, long, short)
}
