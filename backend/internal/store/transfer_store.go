package store

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
)

// TransferStore keeps the transfers users declared and where they want their
// money (issue #382). Implemented by PostgreSQL. Everything is a user's.
type TransferStore interface {
	// ListTransfers returns the user's transfers, newest first.
	ListTransfers(ctx context.Context, userID string) ([]domain.Transfer, error)
	// GetTransfer returns nil when the user has no such transfer.
	GetTransfer(ctx context.Context, userID, id string) (*domain.Transfer, error)
	// ChangeTransfers runs change over all of the user's transfers and stores
	// those it returns: one without an id is new, and is given one. Nothing else
	// changes the user's transfers while it runs, so that two followers cannot
	// put one movement on two transfers. It returns what was stored. An error of
	// change is returned as it is, and nothing is stored.
	ChangeTransfers(ctx context.Context, userID string,
		change func([]domain.Transfer) ([]domain.Transfer, error)) ([]domain.Transfer, error)
	// UsersWithOpenTransfers returns the users who have a transfer to follow,
	// and those whose move Gembo sent in the last day.
	UsersWithOpenTransfers(ctx context.Context) ([]string, error)

	// ListRebalanceSettings returns the user's targets, by coin.
	ListRebalanceSettings(ctx context.Context, userID string) ([]domain.RebalanceSettings, error)
	SetRebalanceSettings(ctx context.Context, s domain.RebalanceSettings) error
	// DeleteRebalanceSettings says whether the user had any for the coin.
	DeleteRebalanceSettings(ctx context.Context, userID, coin string) (bool, error)
}
