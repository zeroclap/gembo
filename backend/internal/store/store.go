package store

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
)

// Store defines the storage interface for market data.
type Store interface {
	// Markets
	SetMarket(ctx context.Context, m domain.Market) error
	GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error)
	ListMarkets(ctx context.Context, exchangeID string) ([]domain.Market, error)

	// Tickers
	SetTicker(ctx context.Context, t domain.Ticker) error
	// SetTickers stores many in one round trip, each as SetTicker would (issue
	// #248). The collector writes through it.
	SetTickers(ctx context.Context, ts []domain.Ticker) error
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
	ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error)

	// Funding Rates
	SetFundingRate(ctx context.Context, fr domain.FundingRate) error
	// SetFundingRates stores many in one round trip, each as SetFundingRate
	// would (issue #248).
	SetFundingRates(ctx context.Context, frs []domain.FundingRate) error
	GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error)
	ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error)

	// Balances
	SetBalance(ctx context.Context, b domain.Balance) error
	ListBalances(ctx context.Context, userID, exchangeID string) ([]domain.Balance, error)

	// Arbitrage (unified collection across all strategy types)
	SetArbitrage(ctx context.Context, a domain.Arbitrage) error
	// GetArbitrage finds the one opportunity of two exchanges, whichever way
	// round they are named. A caller that means a direction checks
	// domain.Arbitrage.Direction.
	GetArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error)
	// ListArbitrage reads the opportunities of one strategy, those of one symbol,
	// or one page of them (ArbitrageQuery). A read of a symbol touches only that
	// symbol's rows, whatever the store holds (issue #232).
	ListArbitrage(ctx context.Context, q ArbitrageQuery) (ArbitragePage, error)
	RemoveArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error

	// Admin
	FlushAll(ctx context.Context) (int64, error)
}
