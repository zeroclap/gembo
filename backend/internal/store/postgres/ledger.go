package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var _ store.LedgerStore = (*Store)(nil)

// holdingStatuses are the statuses of a position that holds exposure or a request
// for it.
const holdingStatuses = `('pending', 'opening', 'open', 'partially_open', 'closing')`

// SaveLedgerEntries stores rows once each.
func (s *Store) SaveLedgerEntries(ctx context.Context, entries []domain.LedgerEntry) error {
	for _, e := range entries {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO ledger_entries (
				user_id, credential_id, exchange_id, entry_key, entry_type, symbol, currency,
				balance_change, price_pnl, funding, fee, order_id, trade_id, client_order_id,
				occurred_at, raw
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (credential_id, entry_key) DO NOTHING`,
			e.UserID, e.CredentialID, e.ExchangeID, e.Key, e.Type, e.Symbol, e.Currency,
			e.Change, e.PricePnL, e.Funding, e.Fee, e.OrderID, e.TradeID, e.ClientOrderID,
			e.At, nullableJSON(e.Raw),
		)
		if err != nil {
			return fmt.Errorf("postgres save ledger entry: %w", err)
		}
	}
	return nil
}

// ListLedgerEntries returns a user's rows in a span, oldest first.
func (s *Store) ListLedgerEntries(ctx context.Context, userID string, credentialIDs []string, from, to time.Time) ([]domain.LedgerEntry, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT user_id, credential_id, exchange_id, entry_key, entry_type, symbol, currency,
			balance_change, price_pnl, funding, fee, order_id, trade_id, client_order_id,
			occurred_at, raw
		FROM ledger_entries
		WHERE user_id = $1 AND occurred_at >= $2 AND occurred_at < $3
			AND (COALESCE(cardinality($4::uuid[]), 0) = 0 OR credential_id = ANY($4::uuid[]))
		ORDER BY occurred_at ASC, entry_key ASC`, userID, from, to, credentialIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres list ledger entries: %w", err)
	}
	defer rows.Close()

	entries := []domain.LedgerEntry{}
	for rows.Next() {
		var e domain.LedgerEntry
		var raw []byte
		if err := rows.Scan(
			&e.UserID, &e.CredentialID, &e.ExchangeID, &e.Key, &e.Type, &e.Symbol, &e.Currency,
			&e.Change, &e.PricePnL, &e.Funding, &e.Fee, &e.OrderID, &e.TradeID, &e.ClientOrderID,
			&e.At, &raw,
		); err != nil {
			return nil, fmt.Errorf("postgres scan ledger entry: %w", err)
		}
		e.Raw = raw
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list ledger entries: %w", err)
	}
	return entries, nil
}

// ListLedgerCoverage returns what has been read of each credential's ledger.
func (s *Store) ListLedgerCoverage(ctx context.Context, userID string) ([]domain.LedgerCoverage, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT user_id, credential_id, exchange_id, covered_from, covered_to, updated_at
		FROM ledger_coverage WHERE user_id = $1 ORDER BY credential_id`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres list ledger coverage: %w", err)
	}
	defer rows.Close()

	out := []domain.LedgerCoverage{}
	for rows.Next() {
		var c domain.LedgerCoverage
		if err := rows.Scan(&c.UserID, &c.CredentialID, &c.ExchangeID, &c.From, &c.To, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("postgres scan ledger coverage: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list ledger coverage: %w", err)
	}
	return out, nil
}

// ExtendLedgerCoverage joins a span that was read to the one stored when they
// overlap or touch, and replaces it otherwise.
func (s *Store) ExtendLedgerCoverage(ctx context.Context, c domain.LedgerCoverage) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ledger_coverage (credential_id, user_id, exchange_id, covered_from, covered_to, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (credential_id) DO UPDATE SET
			covered_from = CASE
				WHEN EXCLUDED.covered_from <= ledger_coverage.covered_to AND EXCLUDED.covered_to >= ledger_coverage.covered_from
					THEN LEAST(ledger_coverage.covered_from, EXCLUDED.covered_from)
				ELSE EXCLUDED.covered_from END,
			covered_to = CASE
				WHEN EXCLUDED.covered_from <= ledger_coverage.covered_to AND EXCLUDED.covered_to >= ledger_coverage.covered_from
					THEN GREATEST(ledger_coverage.covered_to, EXCLUDED.covered_to)
				ELSE EXCLUDED.covered_to END,
			updated_at = NOW()`,
		c.CredentialID, c.UserID, c.ExchangeID, c.From, c.To,
	)
	if err != nil {
		return fmt.Errorf("postgres extend ledger coverage: %w", err)
	}
	return nil
}

// SaveEquitySnapshot stores a snapshot.
func (s *Store) SaveEquitySnapshot(ctx context.Context, snap *domain.EquitySnapshot) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO equity_snapshots (
			user_id, credential_id, exchange_id, taken_at, reason, position_id,
			currency, total, free, used, open_positions
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id`,
		snap.UserID, snap.CredentialID, snap.ExchangeID, snap.TakenAt, snap.Reason, nullableString(snap.PositionID),
		snap.Currency, snap.Total, snap.Free, snap.Used, snap.OpenPositions,
	).Scan(&snap.ID)
	if err != nil {
		return fmt.Errorf("postgres save equity snapshot: %w", err)
	}
	return nil
}

const equityColumns = `id, user_id, credential_id, exchange_id, taken_at, reason, COALESCE(position_id::text, ''),
	currency, total, free, used, open_positions`

func scanEquity(row interface{ Scan(...any) error }) (domain.EquitySnapshot, error) {
	var snap domain.EquitySnapshot
	err := row.Scan(&snap.ID, &snap.UserID, &snap.CredentialID, &snap.ExchangeID, &snap.TakenAt, &snap.Reason,
		&snap.PositionID, &snap.Currency, &snap.Total, &snap.Free, &snap.Used, &snap.OpenPositions)
	return snap, err
}

// ListEquitySnapshots returns a user's snapshots in a span, oldest first.
func (s *Store) ListEquitySnapshots(ctx context.Context, userID string, from, to time.Time) ([]domain.EquitySnapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+equityColumns+` FROM equity_snapshots
		WHERE user_id = $1 AND taken_at >= $2 AND taken_at < $3
		ORDER BY taken_at ASC, id ASC`, userID, from, to,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres list equity snapshots: %w", err)
	}
	defer rows.Close()

	out := []domain.EquitySnapshot{}
	for rows.Next() {
		snap, err := scanEquity(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres scan equity snapshot: %w", err)
		}
		out = append(out, snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list equity snapshots: %w", err)
	}
	return out, nil
}

// LastEquitySnapshotBefore returns the latest snapshot of a credential taken
// before t, or nil.
func (s *Store) LastEquitySnapshotBefore(ctx context.Context, userID, credentialID string, t time.Time) (*domain.EquitySnapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+equityColumns+` FROM equity_snapshots
		WHERE user_id = $1 AND credential_id = $2 AND taken_at < $3
		ORDER BY taken_at DESC, id DESC LIMIT 1`, userID, credentialID, t,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres last equity snapshot: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	snap, err := scanEquity(rows)
	if err != nil {
		return nil, fmt.Errorf("postgres scan equity snapshot: %w", err)
	}
	return &snap, nil
}

// LedgerAccounts returns the credentials that positions changed since the given
// time, or that hold exposure, used on either leg, with the currencies the
// positions settle in.
func (s *Store) LedgerAccounts(ctx context.Context, since time.Time) ([]domain.LedgerAccount, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT user_id, credential_id, exchange_id,
			COALESCE(array_agg(DISTINCT settle) FILTER (WHERE settle <> ''), '{}') AS currencies
		FROM (
			SELECT user_id, long_credential_id AS credential_id, long_exchange_id AS exchange_id,
				updated_at, status, split_part(split_part(symbol, ':', 2), '-', 1) AS settle
			FROM positions
			UNION ALL
			SELECT user_id, short_credential_id, short_exchange_id,
				updated_at, status, split_part(split_part(symbol, ':', 2), '-', 1)
			FROM positions
		) legs
		WHERE updated_at >= $1 OR status IN `+holdingStatuses+`
		GROUP BY user_id, credential_id, exchange_id
		ORDER BY user_id, credential_id`, since,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres ledger accounts: %w", err)
	}
	defer rows.Close()

	var out []domain.LedgerAccount
	for rows.Next() {
		var a domain.LedgerAccount
		if err := rows.Scan(&a.UserID, &a.CredentialID, &a.ExchangeID, &a.Currencies); err != nil {
			return nil, fmt.Errorf("postgres scan ledger account: %w", err)
		}
		// The query reads the coin from the symbol, which is not where a venue with
		// a settle coin of its own states it (issue #339).
		if asset, ok := domain.VenueSettleAsset(a.ExchangeID); ok {
			a.Currencies = []string{asset}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres ledger accounts: %w", err)
	}
	return out, nil
}

// CountOpenPositionsOnCredential counts the positions that hold exposure on a
// credential, as either leg.
func (s *Store) CountOpenPositionsOnCredential(ctx context.Context, userID, credentialID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM positions
		WHERE user_id = $1 AND status IN `+holdingStatuses+`
			AND (long_credential_id = $2 OR short_credential_id = $2)`, userID, credentialID,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("postgres count open positions: %w", err)
	}
	return n, nil
}
