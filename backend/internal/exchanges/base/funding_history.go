package base

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// FundingHistoryReader reads the funding settlements a venue has published.
// The public adapters of Bybit, Binance, OKX, Gate, HTX, KuCoin, Aster,
// Hyperliquid and Bitget implement it.
type FundingHistoryReader interface {
	// FundingSettlements returns the settlements of symbol from since through
	// until, both included, oldest first and one per settlement time. Times are
	// whole seconds. A venue with no settlement there returns an empty slice.
	// How far back a venue keeps them differs: about 94 days on OKX, 180 days
	// on Gate. The interval is not returned: no venue states it here.
	FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error)
}

// AllFundingHistoryReader is a FundingHistoryReader whose venue also serves
// every contract's settlements in one call (Binance).
type AllFundingHistoryReader interface {
	FundingHistoryReader

	// AllFundingSettlements is FundingSettlements for every contract at once,
	// ordered by settlement time and then symbol. A contract the adapter's
	// market list does not hold (listed since it was loaded, or delisted) is
	// left out.
	AllFundingSettlements(ctx context.Context, since, until time.Time) ([]domain.FundingSettlement, error)
}
