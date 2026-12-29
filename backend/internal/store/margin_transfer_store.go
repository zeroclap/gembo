package store

import (
	"context"
	"errors"

	"github.com/zeroclap/gembo/internal/domain"
)

// ErrMarginTransferInFlight is a transfer asked for on a leg that has one which
// has not ended.
var ErrMarginTransferInFlight = errors.New("a margin transfer on this leg has not ended")

// MarginTransferStore keeps margin transfers (issue #352). Its writes are
// conditional on the state the transfer is in, so that none is sent twice and
// none that ended is changed.
type MarginTransferStore interface {
	// CreateMarginTransfer stores a requested transfer and sets its ID and time.
	// It is ErrMarginTransferInFlight while the leg has one that is requested or
	// being sent.
	CreateMarginTransfer(ctx context.Context, t *domain.MarginTransfer) error
	// GetMarginTransfer returns a user's transfer, or nil.
	GetMarginTransfer(ctx context.Context, userID, id string) (*domain.MarginTransfer, error)
	// ListMarginTransfers returns a position's transfers, newest first.
	ListMarginTransfers(ctx context.Context, userID, positionID string) ([]domain.MarginTransfer, error)
	// ListMarginTransfersInFlight returns every user's requested and sending
	// transfers, for a restart.
	ListMarginTransfersInFlight(ctx context.Context) ([]domain.MarginTransfer, error)
	// StartMarginTransfer claims a requested transfer to send it, storing what was
	// read of the leg before. False when it is not requested any more.
	StartMarginTransfer(ctx context.Context, t *domain.MarginTransfer) (bool, error)
	// FinishMarginTransfer ends a transfer that is requested or being sent as t
	// says, and in the same transaction writes t.Note to the position's error
	// message (domain.MarginNoteCleared when it was made) and the events of its
	// deal. It writes no other column of the position. False when the transfer
	// had already ended.
	FinishMarginTransfer(ctx context.Context, t *domain.MarginTransfer, events ...domain.DealEvent) (bool, error)
}
