package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/store"
)

func (s *Store) encryptCredentialValue(value string) (string, error) {
	if s.credentialCipher == nil {
		return value, nil
	}
	encrypted, err := s.credentialCipher.Encrypt(value)
	if err != nil {
		return "", fmt.Errorf("encrypt credential value: %w", err)
	}
	return encrypted, nil
}

func (s *Store) decryptCredentialValue(value string) (string, error) {
	if s.credentialCipher == nil {
		return value, nil
	}
	decrypted, err := s.credentialCipher.Decrypt(value)
	if err != nil {
		return "", fmt.Errorf("decrypt credential value: %w", err)
	}
	return decrypted, nil
}

// GetUserByEmail returns a user by email, or nil if not found.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	const q = `SELECT id, email, password_hash, is_staff, can_move_funds, created_at, updated_at FROM users WHERE email = $1`
	row := s.pool.QueryRow(ctx, q, email)

	var u domain.User
	if err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.IsStaff, &u.CanMoveFunds, &u.CreatedAt, &u.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get user by email: %w", err)
	}
	return &u, nil
}

// GetUserByID returns a user by ID, or nil if not found.
func (s *Store) GetUserByID(ctx context.Context, id string) (*domain.User, error) {
	const q = `SELECT id, email, password_hash, is_staff, can_move_funds, created_at, updated_at FROM users WHERE id = $1`
	row := s.pool.QueryRow(ctx, q, id)

	var u domain.User
	if err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.IsStaff, &u.CanMoveFunds, &u.CreatedAt, &u.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get user by id: %w", err)
	}
	return &u, nil
}

// CreateUser inserts a new user record and populates generated fields.
//
// can_resume, which is_staff replaced, is written with it for one release, so
// that the release before this one reads the same right.
func (s *Store) CreateUser(ctx context.Context, u *domain.User) error {
	const q = `
		INSERT INTO users (email, password_hash, is_staff, can_resume, can_move_funds)
		VALUES ($1, $2, $3, $3, $4)
		RETURNING id, created_at, updated_at`
	row := s.pool.QueryRow(ctx, q, u.Email, u.PasswordHash, u.IsStaff, u.CanMoveFunds)
	if err := row.Scan(&u.ID, &u.CreatedAt, &u.UpdatedAt); err != nil {
		return fmt.Errorf("create user: %w", err)
	}
	return nil
}

// ErrUserNotFound is returned by DeleteUser when no user has the email.
var ErrUserNotFound = errors.New("user not found")

// ErrUserHasLivePositions is returned by DeleteUser while the user has a position
// that is not closed or failed: its orders are, or may be, on a venue, and
// deleting the rows would leave exposure that Gembo no longer knows about.
var ErrUserHasLivePositions = errors.New("user has positions that are not closed")

// UserDeletion says what DeleteUser removed, or with apply false what it would.
type UserDeletion struct {
	ID    string
	Email string
	// LivePositions are the positions that are not closed or failed. When there
	// are any, nothing is deleted.
	LivePositions int
	// Positions counts every position of the user, which go with it together with
	// their orders, fills, P&L and funding rows.
	Positions   int
	Credentials int
	// Applied is whether the deletion was committed.
	Applied bool
}

// DeleteUser removes the user with this email and everything that belongs to
// it (credentials, positions and what hangs on them), in one transaction. It
// refuses with ErrUserHasLivePositions while any position is not closed or
// failed, and with ErrUserNotFound for an unknown email.
//
// With apply false the whole deletion is carried out and then rolled back, so
// the counts returned are exactly what apply true would remove.
func (s *Store) DeleteUser(ctx context.Context, email string, apply bool) (*UserDeletion, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("delete user: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var d UserDeletion
	// The row is locked, so that a position cannot be created for the user between
	// the check below and the delete.
	err = tx.QueryRow(ctx, `SELECT id, email FROM users WHERE email = $1 FOR UPDATE`, email).Scan(&d.ID, &d.Email)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("delete user: look up %s: %w", email, err)
	}
	err = tx.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE status NOT IN ('closed', 'failed'))
		FROM positions WHERE user_id = $1`, d.ID).Scan(&d.Positions, &d.LivePositions)
	if err != nil {
		return nil, fmt.Errorf("delete user: count positions: %w", err)
	}
	if d.LivePositions > 0 {
		return &d, ErrUserHasLivePositions
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM exchange_credentials WHERE user_id = $1`, d.ID).Scan(&d.Credentials); err != nil {
		return nil, fmt.Errorf("delete user: count credentials: %w", err)
	}
	// Positions go first: they point at credentials with ON DELETE RESTRICT, which
	// the cascade from the user would otherwise hit.
	if _, err := tx.Exec(ctx, `DELETE FROM positions WHERE user_id = $1`, d.ID); err != nil {
		return nil, fmt.Errorf("delete user: delete positions: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, d.ID); err != nil {
		return nil, fmt.Errorf("delete user: delete user: %w", err)
	}
	if apply {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("delete user: commit: %w", err)
		}
		d.Applied = true
	}
	return &d, nil
}

// credentialColumns are what scanCredential reads, in its order.
const credentialColumns = `id, user_id, exchange_id, title, api_key, api_secret, COALESCE(passphrase, ''), is_default,
	COALESCE(venue_account_id::text, ''), key_check, created_at, updated_at`

// scanCredential reads one row of credentialColumns, with its secrets decrypted.
func (s *Store) scanCredential(row pgx.Row) (domain.ExchangeCredential, error) {
	var c domain.ExchangeCredential
	if err := row.Scan(&c.ID, &c.UserID, &c.ExchangeID, &c.Title, &c.APIKey, &c.APISecret, &c.Passphrase, &c.IsDefault,
		&c.VenueAccountID, &c.Check, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return c, fmt.Errorf("scan exchange credential: %w", err)
	}
	if err := s.decryptSecrets(&c.APIKey, &c.APISecret, &c.Passphrase); err != nil {
		return c, fmt.Errorf("exchange credential: %w", err)
	}
	return c, nil
}

// decryptSecrets decrypts a stored key, its secret and its passphrase in place.
func (s *Store) decryptSecrets(apiKey, apiSecret, passphrase *string) error {
	for _, f := range []struct {
		name  string
		value *string
	}{{"api key", apiKey}, {"api secret", apiSecret}, {"passphrase", passphrase}} {
		plain, err := s.decryptCredentialValue(*f.value)
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", f.name, err)
		}
		*f.value = plain
	}
	return nil
}

func (s *Store) listCredentials(ctx context.Context, where string, args ...any) ([]domain.ExchangeCredential, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+credentialColumns+` FROM exchange_credentials `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	creds := make([]domain.ExchangeCredential, 0)
	for rows.Next() {
		c, err := s.scanCredential(rows)
		if err != nil {
			return nil, err
		}
		creds = append(creds, c)
	}
	return creds, rows.Err()
}

// ListExchangeCredentialsByUserID returns all credentials for a user.
func (s *Store) ListExchangeCredentialsByUserID(ctx context.Context, userID string) ([]domain.ExchangeCredential, error) {
	creds, err := s.listCredentials(ctx, `WHERE user_id = $1 ORDER BY exchange_id ASC, created_at ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list exchange credentials by user id: %w", err)
	}
	return creds, nil
}

// ListExchangeCredentials returns all credentials across users.
func (s *Store) ListExchangeCredentials(ctx context.Context) ([]domain.ExchangeCredential, error) {
	creds, err := s.listCredentials(ctx, `ORDER BY user_id ASC, exchange_id ASC, created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list exchange credentials: %w", err)
	}
	return creds, nil
}

// CountUnencryptedExchangeCredentials returns how many exchange credentials and
// read keys, across users, have a key, secret or passphrase stored as given.
func (s *Store) CountUnencryptedExchangeCredentials(ctx context.Context) (int, error) {
	// An empty or null field holds nothing: Encrypt leaves it empty.
	const q = `
		SELECT count(*)
		FROM (
			SELECT api_key, api_secret, passphrase FROM exchange_credentials
			UNION ALL
			SELECT api_key, api_secret, passphrase FROM venue_account_keys
		) AS stored
		WHERE (api_key <> '' AND NOT starts_with(api_key, $1))
			OR (api_secret <> '' AND NOT starts_with(api_secret, $1))
			OR (passphrase <> '' AND NOT starts_with(passphrase, $1))`

	var n int
	if err := s.pool.QueryRow(ctx, q, security.EncryptedPrefix).Scan(&n); err != nil {
		return 0, fmt.Errorf("count unencrypted exchange credentials: %w", err)
	}
	return n, nil
}

// GetExchangeCredentialByID returns a credential by id scoped to a user.
func (s *Store) GetExchangeCredentialByID(ctx context.Context, userID, credentialID string) (*domain.ExchangeCredential, error) {
	c, err := s.scanCredential(s.pool.QueryRow(ctx,
		`SELECT `+credentialColumns+` FROM exchange_credentials WHERE user_id = $1 AND id = $2`, userID, credentialID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get exchange credential by id: %w", err)
	}
	return &c, nil
}

// CreateExchangeCredential inserts a new exchange credential.
func (s *Store) CreateExchangeCredential(ctx context.Context, c *domain.ExchangeCredential) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("create exchange credential begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if c.IsDefault {
		if _, err := tx.Exec(ctx,
			`UPDATE exchange_credentials SET is_default = FALSE, updated_at = now() WHERE user_id = $1 AND exchange_id = $2 AND is_default = TRUE`,
			c.UserID,
			c.ExchangeID,
		); err != nil {
			return fmt.Errorf("create exchange credential clear defaults: %w", err)
		}
	}

	encryptedAPIKey, err := s.encryptCredentialValue(c.APIKey)
	if err != nil {
		return fmt.Errorf("create exchange credential encrypt api key: %w", err)
	}
	encryptedAPISecret, err := s.encryptCredentialValue(c.APISecret)
	if err != nil {
		return fmt.Errorf("create exchange credential encrypt api secret: %w", err)
	}
	encryptedPassphrase, err := s.encryptCredentialValue(c.Passphrase)
	if err != nil {
		return fmt.Errorf("create exchange credential encrypt passphrase: %w", err)
	}

	const q = `
		INSERT INTO exchange_credentials (user_id, exchange_id, title, api_key, api_secret, passphrase, is_default, venue_account_id, key_check)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid, $9)
		RETURNING id, created_at, updated_at`
	row := tx.QueryRow(ctx, q,
		c.UserID,
		c.ExchangeID,
		c.Title,
		encryptedAPIKey,
		encryptedAPISecret,
		nullableString(encryptedPassphrase),
		c.IsDefault,
		c.VenueAccountID,
		c.Check,
	)
	if err := row.Scan(&c.ID, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return fmt.Errorf("create exchange credential: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("create exchange credential commit: %w", err)
	}
	return nil
}

// UpdateExchangeCredential updates an existing credential and returns true when
// found. A nil check and an empty account leave what is stored of them.
func (s *Store) UpdateExchangeCredential(ctx context.Context, c *domain.ExchangeCredential) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("update exchange credential begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if c.IsDefault {
		if _, err := tx.Exec(ctx,
			`UPDATE exchange_credentials SET is_default = FALSE, updated_at = now() WHERE user_id = $1 AND exchange_id = $2 AND id <> $3 AND is_default = TRUE`,
			c.UserID,
			c.ExchangeID,
			c.ID,
		); err != nil {
			return false, fmt.Errorf("update exchange credential clear defaults: %w", err)
		}
	}

	encryptedAPIKey, err := s.encryptCredentialValue(c.APIKey)
	if err != nil {
		return false, fmt.Errorf("update exchange credential encrypt api key: %w", err)
	}
	encryptedAPISecret, err := s.encryptCredentialValue(c.APISecret)
	if err != nil {
		return false, fmt.Errorf("update exchange credential encrypt api secret: %w", err)
	}
	encryptedPassphrase, err := s.encryptCredentialValue(c.Passphrase)
	if err != nil {
		return false, fmt.Errorf("update exchange credential encrypt passphrase: %w", err)
	}

	const q = `
		UPDATE exchange_credentials
		SET exchange_id = $3,
			title = $4,
			api_key = $5,
			api_secret = $6,
			passphrase = $7,
			is_default = $8,
			venue_account_id = COALESCE(NULLIF($9, '')::uuid, venue_account_id),
			key_check = COALESCE($10, key_check),
			updated_at = now()
		WHERE id = $1 AND user_id = $2
		RETURNING created_at, updated_at`
	err = tx.QueryRow(ctx, q,
		c.ID,
		c.UserID,
		c.ExchangeID,
		c.Title,
		encryptedAPIKey,
		encryptedAPISecret,
		nullableString(encryptedPassphrase),
		c.IsDefault,
		c.VenueAccountID,
		c.Check,
	).Scan(&c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("update exchange credential: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("update exchange credential commit: %w", err)
	}
	return true, nil
}

// DeleteExchangeCredential removes a credential by id for a user and returns true when deleted.
// A position's two legs keep their credential (ON DELETE RESTRICT, migration
// 008), so one that any position refers to is store.ErrCredentialInUse.
func (s *Store) DeleteExchangeCredential(ctx context.Context, userID, credentialID string) (bool, error) {
	const q = `DELETE FROM exchange_credentials WHERE user_id = $1 AND id = $2`
	result, err := s.pool.Exec(ctx, q, userID, credentialID)
	if err != nil {
		// By the constraint's name: which error code RESTRICT raises depends on
		// the PostgreSQL version.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) &&
			(pgErr.ConstraintName == "positions_long_credential_fk" || pgErr.ConstraintName == "positions_short_credential_fk") {
			return false, fmt.Errorf("delete exchange credential: %w", store.ErrCredentialInUse)
		}
		return false, fmt.Errorf("delete exchange credential: %w", err)
	}
	return result.RowsAffected() > 0, nil
}

// GetWorkspaces returns the saved arbitrage workspaces for a user.
func (s *Store) GetWorkspaces(ctx context.Context, userID string) ([]domain.ArbitrageWorkspace, error) {
	const q = `SELECT workspaces FROM users WHERE id = $1`
	row := s.pool.QueryRow(ctx, q, userID)

	var raw []byte
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []domain.ArbitrageWorkspace{}, nil
		}
		return nil, fmt.Errorf("get workspaces: %w", err)
	}

	var workspaces []domain.ArbitrageWorkspace
	if err := json.Unmarshal(raw, &workspaces); err != nil {
		return nil, fmt.Errorf("get workspaces unmarshal: %w", err)
	}
	if workspaces == nil {
		return []domain.ArbitrageWorkspace{}, nil
	}
	return workspaces, nil
}

// SaveWorkspaces replaces the saved arbitrage workspaces for a user.
func (s *Store) SaveWorkspaces(ctx context.Context, userID string, workspaces []domain.ArbitrageWorkspace) error {
	data, err := json.Marshal(workspaces)
	if err != nil {
		return fmt.Errorf("save workspaces marshal: %w", err)
	}
	const q = `UPDATE users SET workspaces = $2, updated_at = now() WHERE id = $1`
	if _, err := s.pool.Exec(ctx, q, userID, data); err != nil {
		return fmt.Errorf("save workspaces: %w", err)
	}
	return nil
}
