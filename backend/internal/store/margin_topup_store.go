package store

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// MarginTopUpStore is what position-manager's automatic top-up reads and keeps
// (issue #377). Implemented by PostgreSQL.
type MarginTopUpStore interface {
	// ListMarginTopUps returns the opt-ins of every user's open and partly open
	// positions.
	ListMarginTopUps(ctx context.Context) ([]domain.MarginTopUp, error)
	// ListMarginTopUpStates returns what is kept of the legs of these positions.
	ListMarginTopUpStates(ctx context.Context, positionIDs []string) ([]domain.MarginTopUpState, error)
	// SaveMarginTopUpState stores what is remembered of a leg and, in the same
	// transaction, the events that tell of it. It stores nothing when the
	// position's opt-in is gone.
	SaveMarginTopUpState(ctx context.Context, s domain.MarginTopUpState, events ...domain.DealEvent) error
	// AutoMarginSince is what automatic top-ups sent, or may have sent, since a
	// time: of one leg of a position, and of one account. A failed one sent
	// nothing.
	AutoMarginSince(ctx context.Context, positionID, leg, credentialID string, since time.Time) (
		ofLeg, ofAccount decimal.Decimal, err error)
}

// MarginTopUpSettingsStore is each position's opt-in as the API reads and sets
// it. Implemented by PostgreSQL.
type MarginTopUpSettingsStore interface {
	// GetMarginTopUp returns a user's position's opt-in, or nil.
	GetMarginTopUp(ctx context.Context, userID, positionID string) (*domain.MarginTopUp, error)
	// SetMarginTopUp switches it on or changes it, and sets SetAt. What was told
	// of the position's legs is kept.
	SetMarginTopUp(ctx context.Context, m *domain.MarginTopUp) error
	// DeleteMarginTopUp switches it off. False when it was not on.
	DeleteMarginTopUp(ctx context.Context, userID, positionID string) (bool, error)
	ListMarginTopUpStates(ctx context.Context, positionIDs []string) ([]domain.MarginTopUpState, error)
}
