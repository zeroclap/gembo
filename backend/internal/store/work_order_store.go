package store

import (
	"context"
	"errors"

	"github.com/zeroclap/gembo/internal/domain"
)

// ErrNoChange is what a change of a work order returns to write nothing.
var ErrNoChange = errors.New("no change")

// ErrWorkOrderExists is a second work order that has not ended for one deal or
// position.
var ErrWorkOrderExists = errors.New("the position already has an entry or exit order")

// WorkOrderChange edits a work order that is read under a lock, and returns the
// events of the change. It names no deal, user or position on them: the store
// does, from the order. ErrNoChange writes nothing.
type WorkOrderChange func(*domain.WorkOrder) ([]domain.DealEvent, error)

// WorkOrderStore keeps the work orders (issue #362).
type WorkOrderStore interface {
	// CreateArmedWorkDeal stores d as CreateArmedDeal does, with its work order
	// w, in one transaction. It sets w's id and times.
	CreateArmedWorkDeal(ctx context.Context, d *domain.Deal, w *domain.WorkOrder, armed domain.DealEvent, most int) (bool, error)
	// CreateWorkOrder stores w for the held position it names, with the events.
	// It reports false when that position is not held, and ErrWorkOrderExists
	// when it has an order.
	CreateWorkOrder(ctx context.Context, w *domain.WorkOrder, events ...domain.DealEvent) (bool, error)
	// GetWorkOrder is the user's order with this id, nil when there is none.
	GetWorkOrder(ctx context.Context, userID, id string) (*domain.WorkOrder, error)
	// ListWorkOrders are the user's orders, newest first: those that have not
	// ended, or all.
	ListWorkOrders(ctx context.Context, userID string, all bool) ([]domain.WorkOrder, error)
	// ListActiveWorkOrders are every user's orders that have not ended, for
	// position-manager.
	ListActiveWorkOrders(ctx context.Context) ([]domain.WorkOrder, error)
	// EnterWorkOrder is EnterArmedDeal for a deal with a work order, whose
	// first chunk it claims in the same transaction.
	EnterWorkOrder(ctx context.Context, d *domain.Deal, p *domain.Position, workOrderID string, triggered domain.DealEvent) (bool, error)
	// ChangeWorkOrder writes what change made of the order with this id, with
	// its events, in one transaction, and returns the order. It returns nil and
	// no error when there is none, and the order as it was with ErrNoChange.
	ChangeWorkOrder(ctx context.Context, id string, change WorkOrderChange) (*domain.WorkOrder, error)
	// ApplyWorkFills is ApplyFills and ChangeWorkOrder in one transaction, so
	// that what a chunk filled is counted once.
	ApplyWorkFills(ctx context.Context, userID string, p *domain.Position, orderIDs []string, workOrderID string,
		change WorkOrderChange, events ...domain.DealEvent) (*domain.WorkOrder, error)
}
