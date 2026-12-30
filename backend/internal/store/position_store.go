package store

import (
	"context"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// PositionChange edits a position that is read under a row lock, and returns
// the events of the change. ErrNoChange writes nothing.
type PositionChange func(*domain.Position) ([]domain.DealEvent, error)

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
	// ChangePosition reads the user's position under a row lock, writes what
	// change made of it with its events, as UpdatePosition does, and returns it,
	// in one transaction, so that nothing written meanwhile is lost (issue
	// #362): what a process that does not run the position's orders writes by.
	// It returns nil and no error when there is no such position, and the
	// position as it was read with ErrNoChange.
	ChangePosition(ctx context.Context, userID, id string, change PositionChange) (*domain.Position, error)
	// AppendDealEvents records events that change no position column, such as a
	// held automatic order. An event names its position by PositionID and UserID.
	AppendDealEvents(ctx context.Context, events ...domain.DealEvent) error
	// RecordLiquidation records that the venue forced contracts off legs of a
	// position (issue #221), in one transaction: the liquidation events, of which
	// the timeline holds one for each venue order, and the legs on the position.
	// A leg taken whole makes "liquidated" the close reason of the position, at
	// once when it is closed and when it closes otherwise. It reports whether
	// anything was new.
	RecordLiquidation(ctx context.Context, userID, positionID string, legs []domain.LegLiquidation,
		events ...domain.DealEvent) (bool, error)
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
	// ListUnappliedOrders returns, for every user, the orders whose fill is not
	// yet on their position (issue #362).
	ListUnappliedOrders(ctx context.Context) ([]domain.ExchangeOrder, error)
	// ApplyFills writes a position with those fills and marks the orders
	// applied, in one transaction: a fill is added once. p may be nil, to mark
	// orders that leave nothing to add. A position stored as closing stays so:
	// a close asked for since p was read stands.
	ApplyFills(ctx context.Context, userID string, p *domain.Position, orderIDs []string, events ...domain.DealEvent) error

	// Funding payments
	CreateFundingPayment(ctx context.Context, fp *domain.FundingPayment) error
	CreateFundingPaymentIfNotExists(ctx context.Context, fp *domain.FundingPayment) (bool, error)
	ListFundingPayments(ctx context.Context, userID, positionID string) ([]domain.FundingPayment, error)
	SumFundingPnL(ctx context.Context, userID, positionID string) (decimal.Decimal, error)
	LatestFundingPayment(ctx context.Context, userID, positionID, exchangeID string) (*domain.FundingPayment, error)
}

// DealStore reads deals, arms one, ends one that has not entered and keeps a
// refused one, which have no position. What is written of a deal that has one is
// written by PositionStore, with the position. Every read is of one user's deals,
// and of one instant: what it returns was all true at once.
type DealStore interface {
	// CreateArmedDeal stores d, which has no position, as armed until
	// d.ExpiresAt, with the event of the acceptance (issue #216). It stores
	// nothing, and reports false, when the user already has most armed deals.
	CreateArmedDeal(ctx context.Context, d *domain.Deal, armed domain.DealEvent, most int) (bool, error)
	// CancelDeal ends the user's deal with this id as cancelled, with the event,
	// in one statement, when it has not entered (DealState.Waiting). It reports
	// false, and writes nothing, when there is no such deal. id is a UUID.
	CancelDeal(ctx context.Context, userID, id string, cancelled domain.DealEvent) (bool, error)
	// CreateRefusedDeal stores d, which has no position, as failed and refused at
	// the time of its not_sent event (issue #215). It stores nothing, and reports
	// false, when the user has a refused deal with this key, or already has
	// perDay of them created in the UTC day of the event. The key names the day,
	// so that a refusal is kept once a day.
	CreateRefusedDeal(ctx context.Context, d *domain.Deal, refused domain.DealEvent, key string, perDay int) (bool, error)
	// ReadDeal returns everything stored of the user's deal with this id, or of
	// the one of the position with it, and nil when there is none. id is a UUID.
	ReadDeal(ctx context.Context, userID, id string) (*domain.DealRecord, error)
	// ReadDeals returns the user's deals that match f, newest first, each with
	// its position, its stored P&L and the events f asks for; no orders.
	ReadDeals(ctx context.Context, userID string, f domain.DealFilter) ([]domain.DealRecord, error)
}

// ArmedDealStore is what position-manager does with armed deals (issue #216). A
// change of one is made only while it is still armed, so that a deal enters at
// most once, and not after it was cancelled or its time ran out.
type ArmedDealStore interface {
	// ListArmedDeals returns every user's armed deals.
	ListArmedDeals(ctx context.Context) ([]domain.Deal, error)
	// ExpireDeal ends an armed deal whose time has run out at expired.At. It
	// reports false, and writes nothing, when there is no such deal.
	ExpireDeal(ctx context.Context, userID, id string, expired domain.DealEvent) (bool, error)
	// EnterArmedDeal claims the armed deal d and stores its position p with it,
	// with d.OfferAtCreate as the offer acted on and the triggered event. It
	// reports false, and writes nothing, when the deal is no longer armed or
	// its time has run out at triggered.At.
	EnterArmedDeal(ctx context.Context, d *domain.Deal, p *domain.Position, triggered domain.DealEvent) (bool, error)
	// AppendEventsOfDeals records events of deals with no position, each naming
	// its deal by DealID and UserID.
	AppendEventsOfDeals(ctx context.Context, events ...domain.DealEvent) error
	// ListUnsentArmedPositions returns the pending positions of armed deals.
	ListUnsentArmedPositions(ctx context.Context) ([]domain.Position, error)
}
