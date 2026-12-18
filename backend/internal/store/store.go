package store

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// ArbitrageRef names one stored opportunity: a strategy's row of a symbol on a
// pair of venues, whichever way round they are named.
type ArbitrageRef struct {
	Type      domain.ArbitrageType
	Symbol    string
	ExchangeA string
	ExchangeB string
}

// ArbitrageBatch is what one pass of arbitrage-worker changes (issue #250).
type ArbitrageBatch struct {
	// Set are the opportunities to store, each published on its pair's channel
	// (rediskey.ArbitragePairPubSub).
	Set []domain.Arbitrage
	// Remove are the pairs whose row and member of the set of pairs go, each
	// announced on its pair's channel as a domain.ArbitrageRemoval.
	Remove []ArbitrageRef
	// At is when the worker made the batch, by the clock that sets each row's
	// UpdatedAt: it is the RemovedAt of every removal.
	At time.Time
}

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
	//
	// SetArbitrage stores one opportunity and publishes it on its pair's channel.
	// It is a batch of one.
	SetArbitrage(ctx context.Context, a domain.Arbitrage) error
	// WriteArbitrage stores and removes what a batch says in one round trip
	// (issue #250): arbitrage-worker writes a pass through it. A removal goes after
	// the writes. Each write is published as the row, each removal as a
	// domain.ArbitrageRemoval, on the channel of its pair.
	WriteArbitrage(ctx context.Context, b ArbitrageBatch) error
	// GetArbitrage finds the one opportunity of two exchanges, whichever way
	// round they are named. A caller that means a direction checks
	// domain.Arbitrage.Direction.
	GetArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error)
	// ListArbitrage reads the opportunities of one strategy, those of one symbol,
	// or one page of them (ArbitrageQuery). A read of a symbol touches only that
	// symbol's rows, whatever the store holds (issue #232).
	ListArbitrage(ctx context.Context, q ArbitrageQuery) (ArbitragePage, error)
	// RemoveArbitrage removes one pair's opportunity and announces it. It is a
	// batch of one.
	RemoveArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error

	// Admin
	FlushAll(ctx context.Context) (int64, error)
}
