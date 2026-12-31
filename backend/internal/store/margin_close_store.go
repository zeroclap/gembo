package store

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
)

// MarginCloseStore is what position-manager's closing in time reads and keeps
// (issue #379). Implemented by PostgreSQL.
type MarginCloseStore interface {
	// ListMarginCloses returns the opt-ins of every user's open and partly open
	// positions.
	ListMarginCloses(ctx context.Context) ([]domain.MarginClose, error)
	// ListMarginCloseStates returns what is kept of the legs of these positions.
	ListMarginCloseStates(ctx context.Context, positionIDs []string) ([]domain.MarginCloseState, error)
	// SaveMarginCloseState stores what is remembered of a leg and, in the same
	// transaction, the events that tell of it. It stores nothing when the
	// position's opt-in is gone.
	SaveMarginCloseState(ctx context.Context, s domain.MarginCloseState, events ...domain.DealEvent) error
}

// MarginCloseSettingsStore is each position's opt-in as the API reads and sets
// it. Implemented by PostgreSQL.
type MarginCloseSettingsStore interface {
	// GetMarginClose returns a user's position's opt-in, or nil.
	GetMarginClose(ctx context.Context, userID, positionID string) (*domain.MarginClose, error)
	// SetMarginClose switches it on or changes it, and sets SetAt. What was told
	// of the position's legs is forgotten: the level it was told against may no
	// longer be the level.
	SetMarginClose(ctx context.Context, m *domain.MarginClose) error
	// DeleteMarginClose switches it off. False when it was not on.
	DeleteMarginClose(ctx context.Context, userID, positionID string) (bool, error)
}
