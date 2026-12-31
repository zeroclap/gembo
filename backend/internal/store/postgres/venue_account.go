package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// Accounts at the venues, their read keys and their movements (issue #374).

const venueAccountColumns = `id, user_id, exchange_id, venue_uid, kind, kind_source, parent_uid, parent_source, label, venue_name, created_at, updated_at`

func scanVenueAccount(row pgx.CollectableRow) (domain.VenueAccount, error) {
	var a domain.VenueAccount
	err := row.Scan(&a.ID, &a.UserID, &a.ExchangeID, &a.VenueUID, &a.Kind, &a.KindSource, &a.ParentUID, &a.ParentSource,
		&a.Label, &a.VenueName, &a.CreatedAt, &a.UpdatedAt)
	return a, err
}

// ListVenueAccounts returns the user's accounts.
func (s *Store) ListVenueAccounts(ctx context.Context, userID string) ([]domain.VenueAccount, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+venueAccountColumns+` FROM venue_accounts
		WHERE user_id = $1 ORDER BY exchange_id, created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list venue accounts: %w", err)
	}
	accounts, err := pgx.CollectRows(rows, scanVenueAccount)
	if err != nil {
		return nil, fmt.Errorf("list venue accounts: %w", err)
	}
	return accounts, nil
}

// oneVenueAccount is the account a query found, or nil without one.
func oneVenueAccount(rows pgx.Rows, err error) (*domain.VenueAccount, error) {
	if err != nil {
		return nil, err
	}
	a, err := pgx.CollectOneRow(rows, scanVenueAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetVenueAccount returns the user's account, or nil.
func (s *Store) GetVenueAccount(ctx context.Context, userID, id string) (*domain.VenueAccount, error) {
	a, err := oneVenueAccount(s.pool.Query(ctx, `SELECT `+venueAccountColumns+` FROM venue_accounts
		WHERE user_id = $1 AND id::text = $2`, userID, id))
	if err != nil {
		return nil, fmt.Errorf("get venue account: %w", err)
	}
	return a, nil
}

// SaveVenueAccount stores what a venue said of an account. A kind or a parent it
// did not state leaves the stored one, which the user may have given.
func (s *Store) SaveVenueAccount(ctx context.Context, a domain.VenueAccount) (*domain.VenueAccount, error) {
	if a.Kind == "" {
		a.Kind = domain.VenueAccountUnknown
	}
	saved, err := oneVenueAccount(s.pool.Query(ctx, `
		INSERT INTO venue_accounts AS stored (user_id, exchange_id, venue_uid, kind, kind_source, parent_uid, parent_source, label)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (user_id, exchange_id, venue_uid) DO UPDATE SET
			kind          = CASE WHEN EXCLUDED.kind = 'unknown' THEN stored.kind ELSE EXCLUDED.kind END,
			kind_source   = CASE WHEN EXCLUDED.kind = 'unknown' THEN stored.kind_source ELSE EXCLUDED.kind_source END,
			parent_uid    = CASE WHEN EXCLUDED.parent_uid = '' THEN stored.parent_uid ELSE EXCLUDED.parent_uid END,
			parent_source = CASE WHEN EXCLUDED.parent_uid = '' THEN stored.parent_source ELSE EXCLUDED.parent_source END,
			updated_at    = now()
		RETURNING `+venueAccountColumns,
		a.UserID, a.ExchangeID, a.VenueUID, a.Kind, a.KindSource, a.ParentUID, a.ParentSource, a.Label))
	if err != nil {
		return nil, fmt.Errorf("save venue account: %w", err)
	}
	return saved, nil
}

// DescribeVenueAccount sets what a user may say of an account.
func (s *Store) DescribeVenueAccount(ctx context.Context, a domain.VenueAccount) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE venue_accounts SET label = $3, kind = $4, kind_source = $5, parent_uid = $6, parent_source = $7, venue_name = $8,
			updated_at = now()
		WHERE user_id = $1 AND id = $2`,
		a.UserID, a.ID, a.Label, a.Kind, a.KindSource, a.ParentUID, a.ParentSource, a.VenueName)
	if err != nil {
		return false, fmt.Errorf("describe venue account: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SetCredentialCheck records a check of c, unless c was changed since it was
// read. It leaves updated_at, which says when the credential was changed.
func (s *Store) SetCredentialCheck(ctx context.Context, c domain.ExchangeCredential, accountID string, check domain.KeyCheck) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE exchange_credentials
		SET key_check = $4, venue_account_id = COALESCE(NULLIF($5, '')::uuid, venue_account_id)
		WHERE id = $1 AND user_id = $2 AND updated_at = $3`,
		c.ID, c.UserID, c.UpdatedAt, check, accountID)
	if err != nil {
		return false, fmt.Errorf("set credential check: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// CredentialHasPositions says whether a position refers to the credential.
func (s *Store) CredentialHasPositions(ctx context.Context, userID, credentialID string) (bool, error) {
	var has bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM positions
		WHERE user_id = $1 AND (long_credential_id = $2 OR short_credential_id = $2))`, userID, credentialID).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("credential has positions: %w", err)
	}
	return has, nil
}

// ListVenueAccountKeys returns read keys, of one user or of all.
func (s *Store) ListVenueAccountKeys(ctx context.Context, userID string) ([]domain.VenueAccountKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT k.id, k.user_id, k.account_id, a.exchange_id, k.title, k.api_key, k.api_secret, COALESCE(k.passphrase, ''),
			k.key_check, k.created_at, k.updated_at
		FROM venue_account_keys k JOIN venue_accounts a ON a.id = k.account_id
		WHERE $1 = '' OR k.user_id::text = $1
		ORDER BY k.user_id, a.exchange_id, k.created_at, k.id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list venue account keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.VenueAccountKey, error) {
		var k domain.VenueAccountKey
		if err := row.Scan(&k.ID, &k.UserID, &k.AccountID, &k.ExchangeID, &k.Title, &k.APIKey, &k.APISecret, &k.Passphrase,
			&k.Check, &k.CreatedAt, &k.UpdatedAt); err != nil {
			return k, err
		}
		return k, s.decryptSecrets(&k.APIKey, &k.APISecret, &k.Passphrase)
	})
	if err != nil {
		return nil, fmt.Errorf("list venue account keys: %w", err)
	}
	return keys, nil
}

// CreateVenueAccountKey stores a read key, encrypted as credentials are.
func (s *Store) CreateVenueAccountKey(ctx context.Context, k *domain.VenueAccountKey) error {
	var secrets [3]string
	for i, plain := range []string{k.APIKey, k.APISecret, k.Passphrase} {
		enc, err := s.encryptCredentialValue(plain)
		if err != nil {
			return fmt.Errorf("create venue account key: encrypt: %w", err)
		}
		secrets[i] = enc
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO venue_account_keys (user_id, account_id, title, api_key, api_secret, passphrase, key_check)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at, updated_at`,
		k.UserID, k.AccountID, k.Title, secrets[0], secrets[1], nullableString(secrets[2]), k.Check,
	).Scan(&k.ID, &k.CreatedAt, &k.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create venue account key: %w", err)
	}
	return nil
}

// DeleteVenueAccountKey forgets a read key. Its account and history stay.
func (s *Store) DeleteVenueAccountKey(ctx context.Context, userID, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM venue_account_keys WHERE user_id = $1 AND id::text = $2`, userID, id)
	if err != nil {
		return false, fmt.Errorf("delete venue account key: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SetVenueAccountKeyCheck records a check of a read key, whose secrets never
// change.
func (s *Store) SetVenueAccountKeyCheck(ctx context.Context, id string, check domain.KeyCheck) error {
	if _, err := s.pool.Exec(ctx, `UPDATE venue_account_keys SET key_check = $2 WHERE id = $1`, id, check); err != nil {
		return fmt.Errorf("set venue account key check: %w", err)
	}
	return nil
}

// SaveMovements stores movements once each; one that is stored takes the venue's
// latest word, and keeps what that no longer states.
func (s *Store) SaveMovements(ctx context.Context, movements []domain.Movement) error {
	if len(movements) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, m := range movements {
		var raw any
		if len(m.Raw) > 0 {
			raw = m.Raw
		}
		batch.Queue(`
			INSERT INTO venue_movements AS stored (user_id, account_id, kind, venue_id, coin, amount, from_wallet, to_wallet, fee, fee_coin,
				chain, address, tag, tx_id, status, venue_status, occurred_at, raw)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
			ON CONFLICT (account_id, kind, venue_id) DO UPDATE SET
				amount = EXCLUDED.amount, from_wallet = EXCLUDED.from_wallet, to_wallet = EXCLUDED.to_wallet,
				fee = COALESCE(EXCLUDED.fee, stored.fee),
				fee_coin = COALESCE(NULLIF(EXCLUDED.fee_coin, ''), stored.fee_coin),
				tx_id = COALESCE(NULLIF(EXCLUDED.tx_id, ''), stored.tx_id),
				status = EXCLUDED.status, venue_status = EXCLUDED.venue_status,
				occurred_at = EXCLUDED.occurred_at, raw = EXCLUDED.raw, updated_at = now()
			WHERE (stored.status, stored.venue_status, stored.tx_id, stored.fee, stored.amount, stored.occurred_at)
				IS DISTINCT FROM (EXCLUDED.status, EXCLUDED.venue_status, EXCLUDED.tx_id, EXCLUDED.fee, EXCLUDED.amount, EXCLUDED.occurred_at)`,
			m.UserID, m.AccountID, m.Kind, m.VenueID, m.Coin, m.Amount, m.FromWallet, m.ToWallet, m.Fee, m.FeeCoin,
			m.Chain, m.Address, m.Tag, m.TxID, m.Status, m.VenueStatus, m.At, raw)
	}
	if err := s.pool.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("save movements: %w", err)
	}
	return nil
}

// ListMovements returns a user's movements, newest first.
func (s *Store) ListMovements(ctx context.Context, userID string, f domain.MovementFilter) ([]domain.Movement, error) {
	var from, to *time.Time
	if !f.From.IsZero() {
		from = &f.From
	}
	if !f.To.IsZero() {
		to = &f.To
	}
	var limit *int
	if f.Limit > 0 {
		limit = &f.Limit
	}
	rows, err := s.pool.Query(ctx, selectMovements+`
		WHERE m.user_id = $1
			AND ($2 = '' OR m.account_id::text = $2)
			AND ($3 = '' OR m.kind = $3)
			AND ($4 = '' OR m.coin = $4)
			AND ($5::timestamptz IS NULL OR m.occurred_at >= $5)
			AND ($6::timestamptz IS NULL OR m.occurred_at < $6)
		ORDER BY m.occurred_at DESC, m.id
		LIMIT $7`, userID, f.AccountID, f.Kind, f.Coin, from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("list movements: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanMovement)
	if err != nil {
		return nil, fmt.Errorf("list movements: %w", err)
	}
	return out, nil
}

const selectMovements = `
		SELECT m.id, m.user_id, m.account_id, a.exchange_id, m.kind, m.venue_id, m.coin, m.amount, m.from_wallet, m.to_wallet,
			m.fee, m.fee_coin, m.chain, m.address, m.tag, m.tx_id, m.status, m.venue_status, m.occurred_at, m.purpose
		FROM venue_movements m JOIN venue_accounts a ON a.id = m.account_id`

func scanMovement(row pgx.CollectableRow) (domain.Movement, error) {
	var m domain.Movement
	err := row.Scan(&m.ID, &m.UserID, &m.AccountID, &m.ExchangeID, &m.Kind, &m.VenueID, &m.Coin, &m.Amount, &m.FromWallet, &m.ToWallet,
		&m.Fee, &m.FeeCoin, &m.Chain, &m.Address, &m.Tag, &m.TxID, &m.Status, &m.VenueStatus, &m.At, &m.Purpose)
	m.At = m.At.UTC()
	return m, err
}

// GetMovement returns nil when the user has no such movement.
func (s *Store) GetMovement(ctx context.Context, userID, id string) (*domain.Movement, error) {
	rows, err := s.pool.Query(ctx, selectMovements+` WHERE m.user_id = $1 AND m.id::text = $2`, userID, id)
	if err != nil {
		return nil, fmt.Errorf("get movement: %w", err)
	}
	m, err := pgx.CollectExactlyOneRow(rows, scanMovement)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get movement: %w", err)
	}
	return &m, nil
}

// SetMovementPurpose records what the user says their movements were for.
func (s *Store) SetMovementPurpose(ctx context.Context, userID string, ids []string, purpose string) error {
	if _, err := s.pool.Exec(ctx,
		`UPDATE venue_movements SET purpose = $3, updated_at = now() WHERE user_id = $1 AND id::text = ANY($2)`,
		userID, ids, purpose); err != nil {
		return fmt.Errorf("set movement purpose: %w", err)
	}
	return nil
}

// ListMovementSpans returns what was read whole of the user's accounts.
func (s *Store) ListMovementSpans(ctx context.Context, userID string) ([]domain.MovementSpan, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.account_id, s.kind, s.from_at, s.to_at
		FROM venue_movement_spans s JOIN venue_accounts a ON a.id = s.account_id
		WHERE a.user_id = $1 ORDER BY s.account_id, s.kind, s.from_at`, userID)
	if err != nil {
		return nil, fmt.Errorf("list movement spans: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.MovementSpan, error) {
		var c domain.MovementSpan
		err := row.Scan(&c.AccountID, &c.Kind, &c.From, &c.To)
		c.From, c.To = c.From.UTC(), c.To.UTC()
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("list movement spans: %w", err)
	}
	return out, nil
}

// AddMovementSpan joins c with the stored spans it meets.
func (s *Store) AddMovementSpan(ctx context.Context, c domain.MovementSpan) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One writer an account at a time: two joins at once could leave spans that
		// overlap.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM venue_accounts WHERE id = $1 FOR UPDATE`, c.AccountID); err != nil {
			return err
		}
		var from, to *time.Time
		if err := tx.QueryRow(ctx, `
			WITH met AS (
				DELETE FROM venue_movement_spans
				WHERE account_id = $1 AND kind = $2 AND from_at <= $4 AND to_at >= $3
				RETURNING from_at, to_at
			) SELECT min(from_at), max(to_at) FROM met`, c.AccountID, c.Kind, c.From, c.To).Scan(&from, &to); err != nil {
			return err
		}
		if from != nil && from.Before(c.From) {
			c.From = *from
		}
		if to != nil && to.After(c.To) {
			c.To = *to
		}
		_, err := tx.Exec(ctx, `INSERT INTO venue_movement_spans (account_id, kind, from_at, to_at) VALUES ($1, $2, $3, $4)`,
			c.AccountID, c.Kind, c.From, c.To)
		return err
	})
	if err != nil {
		return fmt.Errorf("add movement span: %w", err)
	}
	return nil
}
