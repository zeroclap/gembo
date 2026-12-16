package store

import (
	"context"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// PositionStore defines the storage interface for position management.
// Implemented by PostgreSQL (durable storage for positions, orders, funding payments).
//
// Every position has a deal (issue #210), and what is written of a position is
// written with the deal's events in one statement: see internal/pkg/dealevent.
type PositionStore interface {
	// Positions

	// CreatePositionWithDeal stores d and p together, with the event of the
	// acceptance, in one transaction. It sets d's and p's ids and times.
	CreatePositionWithDeal(ctx context.Context, d *domain.Deal, p *domain.Position, created domain.DealEvent) error
	GetPosition(ctx context.Context, userID, id string) (*domain.Position, error)
	ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error)
	// UpdatePosition writes a position's mutable fields. With events, the
	// position, the state of its deal and the events are written in one
	// statement, so that either all of them are or none is. A change of status
	// names the event that explains it.
	UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error
	// AppendDealEvents records events that change no position column, such as a
	// held automatic order. An event names its position by PositionID and UserID.
	AppendDealEvents(ctx context.Context, events ...domain.DealEvent) error
	// DeletePosition removes a position, which is pending: nothing was sent.
	// Its deal is cancelled and stays, with the events.
	DeletePosition(ctx context.Context, userID, id string, events ...domain.DealEvent) error

	// Orders
	CreateOrder(ctx context.Context, o *domain.ExchangeOrder) error
	UpdateOrder(ctx context.Context, o *domain.ExchangeOrder) error
	ListOrdersByPosition(ctx context.Context, userID, positionID string) ([]domain.ExchangeOrder, error)
	// ListUnresolvedOrders returns, for every user, the orders with a client
	// order ID whose result is not known (issue #67).
	ListUnresolvedOrders(ctx context.Context) ([]domain.ExchangeOrder, error)

	// Funding payments
	CreateFundingPayment(ctx context.Context, fp *domain.FundingPayment) error
	CreateFundingPaymentIfNotExists(ctx context.Context, fp *domain.FundingPayment) (bool, error)
	ListFundingPayments(ctx context.Context, userID, positionID string) ([]domain.FundingPayment, error)
	SumFundingPnL(ctx context.Context, userID, positionID string) (decimal.Decimal, error)
	LatestFundingPayment(ctx context.Context, userID, positionID, exchangeID string) (*domain.FundingPayment, error)
}

// DealStore reads deals and their events. It is the read side of what
// PositionStore writes.
type DealStore interface {
	// GetDeal returns the user's deal with this id, or the one of the position
	// with it, and nil when there is none.
	GetDeal(ctx context.Context, userID, id string) (*domain.Deal, error)
	// ListDealEvents returns a deal's events in the order they happened.
	ListDealEvents(ctx context.Context, userID, dealID string) ([]domain.DealEvent, error)
}
