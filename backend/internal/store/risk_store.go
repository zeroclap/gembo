package store

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
)

// RiskWatchStore is what the risk watcher of position-manager reads and keeps
// (issue #360). Implemented by PostgreSQL.
type RiskWatchStore interface {
	// ListLegWatches returns what is kept of the legs of these positions.
	ListLegWatches(ctx context.Context, positionIDs []string) ([]domain.LegWatch, error)
	// ListLiquidationLevels returns the levels of those of these users who have set
	// their own.
	ListLiquidationLevels(ctx context.Context, userIDs []string) (map[string]domain.LiquidationLevels, error)
	// SaveLegWatch stores w and raises ns, each prepared by
	// internal/pkg/notify, all or none: what is kept as told was told. A
	// notification whose user already has its dedupe key is left out.
	SaveLegWatch(ctx context.Context, w domain.LegWatch, ns ...domain.Notification) error
}

// LiquidationLevelStore is each user's levels of liquidation warnings, as the API reads
// and sets them. Implemented by PostgreSQL.
type LiquidationLevelStore interface {
	// GetLiquidationLevels returns nil when the user has set none.
	GetLiquidationLevels(ctx context.Context, userID string) (*domain.LiquidationLevels, error)
	SetLiquidationLevels(ctx context.Context, userID string, l domain.LiquidationLevels) error
}
