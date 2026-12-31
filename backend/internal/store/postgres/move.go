package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/store"
)

// Moves that Gembo sends (issue #384): the steps of a transfer, the transfer
// keys, the users' limits and pauses.

var _ store.MoveStore = (*Store)(nil)

// loadSends puts on each of the user's transfers that Gembo sends where its
// sending stands, its steps and what happened to it.
func loadSends(ctx context.Context, q querier, userID string, transfers []domain.Transfer) error {
	rows, err := q.Query(ctx, `SELECT id::text, send_state, send_reason, approved_at, approved_until, reserved_at
		FROM transfers WHERE user_id = $1 AND send_state IS NOT NULL`, userID)
	if err != nil {
		return err
	}
	sends := map[string]*domain.Send{}
	var id string
	var s domain.Send
	if _, err := pgx.ForEachRow(rows, []any{&id, &s.State, &s.Reason, &s.ApprovedAt, &s.ApprovedUntil, &s.ReservedAt}, func() error {
		c := s
		utc(&c.ApprovedAt)
		utc(&c.ApprovedUntil)
		utc(&c.ReservedAt)
		sends[id] = &c
		return nil
	}); err != nil {
		return err
	}
	if len(sends) == 0 {
		return nil
	}
	rows, err = q.Query(ctx, `SELECT transfer_id::text, id::text, n, kind, exchange_id, from_account_id::text, from_wallet,
			to_account_id::text, to_wallet, amount, key_account_id::text, state, attempts, client_id, venue_id, reason, proof,
			claimed_at, sent_at, credited_at
		FROM transfer_steps WHERE user_id = $1 ORDER BY transfer_id, n`, userID)
	if err != nil {
		return err
	}
	var st domain.SendStep
	if _, err := pgx.ForEachRow(rows, []any{&id, &st.ID, &st.N, &st.Kind, &st.ExchangeID, &st.FromAccountID, &st.FromWallet,
		&st.ToAccountID, &st.ToWallet, &st.Amount, &st.KeyAccountID, &st.State, &st.Attempts, &st.ClientID, &st.VenueID, &st.Reason,
		&st.Proof, &st.ClaimedAt, &st.SentAt, &st.CreditedAt}, func() error {
		if send := sends[id]; send != nil {
			c := st
			utc(&c.ClaimedAt)
			utc(&c.SentAt)
			utc(&c.CreditedAt)
			send.Steps = append(send.Steps, c)
		}
		return nil
	}); err != nil {
		return err
	}
	rows, err = q.Query(ctx, `SELECT transfer_id::text, id, step, kind, data->>'detail', at FROM transfer_events
		WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return err
	}
	var e domain.SendEvent
	var detail *string
	if _, err := pgx.ForEachRow(rows, []any{&id, &e.ID, &e.Step, &e.Kind, &detail, &e.At}, func() error {
		if send := sends[id]; send != nil {
			c := e
			c.At = c.At.UTC()
			if detail != nil {
				c.Detail = *detail
			}
			send.Events = append(send.Events, c)
		}
		return nil
	}); err != nil {
		return err
	}
	for i := range transfers {
		transfers[i].Send = sends[transfers[i].ID]
	}
	return nil
}

// saveSend stores the sending of a transfer, within tx.
func saveSend(ctx context.Context, tx pgx.Tx, userID string, t domain.Transfer) error {
	s := t.Send
	if _, err := tx.Exec(ctx, `UPDATE transfers SET send_state = $3, send_reason = $4, approved_at = $5, approved_until = $6,
		reserved_at = $7 WHERE id = $1 AND user_id = $2`,
		t.ID, userID, s.State, s.Reason, s.ApprovedAt, s.ApprovedUntil, s.ReservedAt); err != nil {
		return err
	}
	// The steps of a plan that was approved again are only ever more or changed,
	// and none that was sent is removed.
	if _, err := tx.Exec(ctx, `DELETE FROM transfer_steps WHERE transfer_id = $1 AND n > $2 AND state = 'planned'`,
		t.ID, len(s.Steps)); err != nil {
		return err
	}
	for _, st := range s.Steps {
		if _, err := tx.Exec(ctx, `
			INSERT INTO transfer_steps (transfer_id, user_id, n, kind, exchange_id, from_account_id, from_wallet, to_account_id,
				to_wallet, amount, key_account_id, state, attempts, client_id, venue_id, reason, proof, claimed_at, sent_at, credited_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
			ON CONFLICT (transfer_id, n) DO UPDATE SET
				kind = EXCLUDED.kind, exchange_id = EXCLUDED.exchange_id, from_account_id = EXCLUDED.from_account_id,
				from_wallet = EXCLUDED.from_wallet, to_account_id = EXCLUDED.to_account_id, to_wallet = EXCLUDED.to_wallet,
				amount = EXCLUDED.amount, key_account_id = EXCLUDED.key_account_id, state = EXCLUDED.state,
				attempts = EXCLUDED.attempts, client_id = EXCLUDED.client_id, venue_id = EXCLUDED.venue_id, reason = EXCLUDED.reason,
				proof = EXCLUDED.proof, claimed_at = EXCLUDED.claimed_at, sent_at = EXCLUDED.sent_at,
				credited_at = EXCLUDED.credited_at, updated_at = now()`,
			t.ID, userID, st.N, st.Kind, st.ExchangeID, st.FromAccountID, st.FromWallet, st.ToAccountID, st.ToWallet, st.Amount,
			st.KeyAccountID, st.State, st.Attempts, st.ClientID, st.VenueID, st.Reason, st.Proof, st.ClaimedAt, st.SentAt,
			st.CreditedAt); err != nil {
			return err
		}
	}
	for _, e := range s.Events {
		if e.ID != 0 {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO transfer_events (transfer_id, user_id, step, kind, data, at)
			VALUES ($1, $2, $3, $4, jsonb_build_object('detail', $5::text), $6)`, t.ID, userID, e.Step, e.Kind, e.Detail, e.At); err != nil {
			return err
		}
	}
	for _, n := range s.Notes {
		tellOne(ctx, tx, userID, n)
	}
	return nil
}

// tellOne stores n for one user within tx and without ever failing it, as
// announce does for every user.
func tellOne(ctx context.Context, tx pgx.Tx, userID string, n domain.Notification) {
	n.UserID = userID
	err := notify.Prepare(&n)
	if err == nil {
		err = pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
			if _, err := savepoint.Exec(ctx, `SET LOCAL lock_timeout = '500ms'; SET LOCAL statement_timeout = '2s'`); err != nil {
				return err
			}
			if _, err := insertNotification(ctx, savepoint, n); err != nil {
				return err
			}
			// The bounds are of this insert alone: a savepoint does not end them.
			_, err := savepoint.Exec(ctx, `SET LOCAL lock_timeout = DEFAULT; SET LOCAL statement_timeout = DEFAULT`)
			return err
		})
	}
	if err != nil {
		slog.Error("notification not stored", "topic", n.Topic, "error", err)
	}
}

// UsersWithMovesToSend returns the users wallet-manager has something to do for.
func (s *Store) UsersWithMovesToSend(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT user_id::text FROM transfers WHERE send_state IN ('approved', 'sending')
		UNION SELECT user_id::text FROM transfer_steps WHERE state IN ('submitting', 'submitted', 'unknown')`)
	if err != nil {
		return nil, fmt.Errorf("list users with moves to send: %w", err)
	}
	users, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list users with moves to send: %w", err)
	}
	return users, nil
}

// ListTransferKeys returns the user's transfer keys, sealed.
func (s *Store) ListTransferKeys(ctx context.Context, userID string) ([]domain.TransferKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, user_id::text, account_id::text, exchange_id, venue_uid, title, key_hint, key_fingerprint,
			sealed, key_check, created_at
		FROM venue_transfer_keys WHERE user_id::text = $1 ORDER BY exchange_id, created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list transfer keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.TransferKey, error) {
		var k domain.TransferKey
		err := row.Scan(&k.ID, &k.UserID, &k.AccountID, &k.ExchangeID, &k.VenueUID, &k.Title, &k.KeyHint, &k.Fingerprint,
			&k.Sealed, &k.Check, &k.CreatedAt)
		k.CreatedAt = k.CreatedAt.UTC()
		return k, err
	})
	if err != nil {
		return nil, fmt.Errorf("list transfer keys: %w", err)
	}
	return keys, nil
}

// CreateTransferKey stores a sealed key.
func (s *Store) CreateTransferKey(ctx context.Context, k *domain.TransferKey) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO venue_transfer_keys
			(id, user_id, account_id, exchange_id, venue_uid, title, key_hint, key_fingerprint, sealed, key_check)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING created_at`,
		k.ID, k.UserID, k.AccountID, k.ExchangeID, k.VenueUID, k.Title, k.KeyHint, k.Fingerprint, k.Sealed, k.Check).
		Scan(&k.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return store.ErrTransferKeyExists
	}
	if err != nil {
		return fmt.Errorf("create transfer key: %w", err)
	}
	k.CreatedAt = k.CreatedAt.UTC()
	return nil
}

// DeleteTransferKey forgets a transfer key.
func (s *Store) DeleteTransferKey(ctx context.Context, userID, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM venue_transfer_keys WHERE user_id::text = $1 AND id::text = $2`, userID, id)
	if err != nil {
		return false, fmt.Errorf("delete transfer key: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListTransferLimits returns the user's limits.
func (s *Store) ListTransferLimits(ctx context.Context, userID string) ([]domain.TransferLimits, error) {
	rows, err := s.pool.Query(ctx, `SELECT coin, per_transfer, per_day, per_destination_per_day, in_transit, updated_at
		FROM transfer_limits WHERE user_id::text = $1 ORDER BY coin`, userID)
	if err != nil {
		return nil, fmt.Errorf("list transfer limits: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.TransferLimits, error) {
		var l domain.TransferLimits
		err := row.Scan(&l.Coin, &l.PerTransfer, &l.PerDay, &l.PerDestinationPerDay, &l.InTransit, &l.UpdatedAt)
		l.UpdatedAt = l.UpdatedAt.UTC()
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("list transfer limits: %w", err)
	}
	return out, nil
}

// SetTransferLimits stores the user's limits of a coin.
func (s *Store) SetTransferLimits(ctx context.Context, userID string, l domain.TransferLimits) error {
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO transfer_limits (user_id, coin, per_transfer, per_day, per_destination_per_day, in_transit, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_id, coin) DO UPDATE SET per_transfer = EXCLUDED.per_transfer, per_day = EXCLUDED.per_day,
			per_destination_per_day = EXCLUDED.per_destination_per_day, in_transit = EXCLUDED.in_transit,
			updated_at = EXCLUDED.updated_at`,
		userID, l.Coin, l.PerTransfer, l.PerDay, l.PerDestinationPerDay, l.InTransit, l.UpdatedAt); err != nil {
		return fmt.Errorf("set transfer limits: %w", err)
	}
	return nil
}

// DeleteTransferLimits removes the user's limits of a coin.
func (s *Store) DeleteTransferLimits(ctx context.Context, userID, coin string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM transfer_limits WHERE user_id::text = $1 AND coin = $2`, userID, coin)
	if err != nil {
		return false, fmt.Errorf("delete transfer limits: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// TransferPause returns when the user paused their moves.
func (s *Store) TransferPause(ctx context.Context, userID string) (*time.Time, error) {
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT paused_at FROM transfer_pauses WHERE user_id::text = $1`, userID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read transfer pause: %w", err)
	}
	at = at.UTC()
	return &at, nil
}

// PauseTransfers holds the user's moves; pausing again keeps the first time.
func (s *Store) PauseTransfers(ctx context.Context, userID string) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO transfer_pauses (user_id) VALUES ($1) ON CONFLICT (user_id) DO NOTHING`,
		userID); err != nil {
		return fmt.Errorf("pause transfers: %w", err)
	}
	return nil
}

// ResumeTransfers lets the user's moves go on.
func (s *Store) ResumeTransfers(ctx context.Context, userID string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM transfer_pauses WHERE user_id::text = $1`, userID); err != nil {
		return fmt.Errorf("resume transfers: %w", err)
	}
	return nil
}

// AccountShared says whether another user has the account at the venue too.
func (s *Store) AccountShared(ctx context.Context, userID, accountID string) (bool, error) {
	var shared bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM venue_accounts mine
			JOIN venue_accounts theirs ON theirs.exchange_id = mine.exchange_id AND theirs.venue_uid = mine.venue_uid
				AND theirs.user_id <> mine.user_id
			WHERE mine.user_id = $1 AND mine.id::text = $2)`, userID, accountID).Scan(&shared)
	if err != nil {
		return false, fmt.Errorf("read who has the account: %w", err)
	}
	return shared, nil
}

// CredentialAccounts returns the account of each trading credential.
func (s *Store) CredentialAccounts(ctx context.Context, userID string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text, venue_account_id::text FROM exchange_credentials
		WHERE user_id::text = $1 AND venue_account_id IS NOT NULL`, userID)
	if err != nil {
		return nil, fmt.Errorf("list credential accounts: %w", err)
	}
	out := map[string]string{}
	var credential, account string
	if _, err := pgx.ForEachRow(rows, []any{&credential, &account}, func() error {
		out[credential] = account
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list credential accounts: %w", err)
	}
	return out, nil
}

// AccountsBusy returns what is being done on each of the user's accounts.
func (s *Store) AccountsBusy(ctx context.Context, userID string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.venue_account_id::text, 'a position on it is opening or closing' FROM positions p
			JOIN exchange_credentials c ON c.id IN (p.long_credential_id, p.short_credential_id)
			WHERE p.user_id::text = $1 AND c.venue_account_id IS NOT NULL AND p.status IN ('pending', 'opening', 'closing')
		UNION SELECT c.venue_account_id::text, 'an order on it has no known outcome yet' FROM orders o
			JOIN positions p ON p.id = o.position_id
			JOIN exchange_credentials c ON c.id = CASE o.leg WHEN 'long' THEN p.long_credential_id ELSE p.short_credential_id END
			WHERE p.user_id::text = $1 AND c.venue_account_id IS NOT NULL
				AND (o.unapplied OR o.client_order_id IS NOT NULL AND o.status IN ('pending', 'submitted', 'unknown', 'open'))
		UNION SELECT c.venue_account_id::text, 'margin is being added on it' FROM margin_transfers m
			JOIN exchange_credentials c ON c.id = m.credential_id
			WHERE m.user_id::text = $1 AND c.venue_account_id IS NOT NULL AND m.state IN ('requested', 'sending')`, userID)
	if err != nil {
		return nil, fmt.Errorf("list busy accounts: %w", err)
	}
	out := map[string]string{}
	var account, why string
	if _, err := pgx.ForEachRow(rows, []any{&account, &why}, func() error {
		out[account] = why
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list busy accounts: %w", err)
	}
	return out, nil
}

// SaveWalletManager stores the settings wallet-manager enforces.
func (s *Store) SaveWalletManager(ctx context.Context, settings json.RawMessage) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO wallet_manager (id, settings, seen_at) VALUES (TRUE, $1, now())
		ON CONFLICT (id) DO UPDATE SET settings = EXCLUDED.settings, seen_at = now()`, []byte(settings)); err != nil {
		return fmt.Errorf("save wallet-manager's settings: %w", err)
	}
	return nil
}

// WalletManager returns the stored settings and when they were stored.
func (s *Store) WalletManager(ctx context.Context) (json.RawMessage, time.Time, error) {
	var settings []byte
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT settings, seen_at FROM wallet_manager WHERE id`).Scan(&settings, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read wallet-manager's settings: %w", err)
	}
	return settings, at.UTC(), nil
}
