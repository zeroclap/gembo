package store

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
)

// WorkWatchStore is what the rule watcher of position-manager reads and keeps
// (issue #371). Implemented by PostgreSQL.
type WorkWatchStore interface {
	// ListWorkWatches returns what was told of these work orders.
	ListWorkWatches(ctx context.Context, orderIDs []string) ([]domain.WorkWatch, error)
	// ListRuleWarningDistances returns the distances of those of these users
	// who have set any.
	ListRuleWarningDistances(ctx context.Context, userIDs []string) (map[string]domain.RuleWarningDistances, error)
	// SaveWorkWatch stores w and raises ns, each prepared by
	// internal/pkg/notify, all or none: what is kept as told was told. A
	// notification whose user already has its dedupe key is left out.
	SaveWorkWatch(ctx context.Context, w domain.WorkWatch, ns ...domain.Notification) error
}

// RuleWarningStore is each user's distances at which a rule is close, as the
// API reads and sets them. Implemented by PostgreSQL.
type RuleWarningStore interface {
	// GetRuleWarningDistances returns null distances when the user has set none.
	GetRuleWarningDistances(ctx context.Context, userID string) (domain.RuleWarningDistances, error)
	SetRuleWarningDistances(ctx context.Context, userID string, d domain.RuleWarningDistances) error
}
