package store

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// LedgerStore keeps the rows of the venues' own ledgers, how much of each has
// been read, and the equity snapshots taken of each credential (issue #70).
// Implemented by PostgreSQL.
type LedgerStore interface {
	// SaveLedgerEntries stores rows once each, by credential and key. A row
	// already stored is left as it is.
	SaveLedgerEntries(ctx context.Context, entries []domain.LedgerEntry) error
	// ListLedgerEntries returns a user's rows with from <= time < to, oldest
	// first. With no credential IDs it returns the rows of every credential.
	ListLedgerEntries(ctx context.Context, userID string, credentialIDs []string, from, to time.Time) ([]domain.LedgerEntry, error)

	// ListLedgerCoverage returns, for each credential of the user that has any,
	// the span of its ledger that has been read whole.
	ListLedgerCoverage(ctx context.Context, userID string) ([]domain.LedgerCoverage, error)
	// ExtendLedgerCoverage records that a credential's ledger was read whole from
	// c.From to c.To. A span that overlaps or touches the one stored joins it; any
	// other replaces it, since a gap in the ledger is not covered.
	ExtendLedgerCoverage(ctx context.Context, c domain.LedgerCoverage) error

	SaveEquitySnapshot(ctx context.Context, s *domain.EquitySnapshot) error
	// ListEquitySnapshots returns a user's snapshots with from <= taken_at < to,
	// oldest first.
	ListEquitySnapshots(ctx context.Context, userID string, from, to time.Time) ([]domain.EquitySnapshot, error)
	// LastEquitySnapshotBefore returns the latest snapshot of a credential taken
	// before t, or nil.
	LastEquitySnapshotBefore(ctx context.Context, userID, credentialID string, t time.Time) (*domain.EquitySnapshot, error)

	// LedgerAccounts returns the credentials of every user that a position of
	// theirs used and that either changed since the given time or still holds
	// exposure.
	LedgerAccounts(ctx context.Context, since time.Time) ([]domain.LedgerAccount, error)
	// CountOpenPositionsOnCredential counts the positions that hold exposure on a
	// credential, as either leg.
	CountOpenPositionsOnCredential(ctx context.Context, userID, credentialID string) (int, error)
}
