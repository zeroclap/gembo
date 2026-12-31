package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// Declared transfers and rebalance settings (issue #382).

const selectTransfers = `SELECT id, user_id, body FROM transfers`

func scanTransfer(row pgx.CollectableRow) (domain.Transfer, error) {
	var id, userID string
	var body []byte
	var t domain.Transfer
	if err := row.Scan(&id, &userID, &body); err != nil {
		return t, err
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return t, fmt.Errorf("transfer %s: %w", id, err)
	}
	t.ID, t.UserID = id, userID
	// What Gembo sends of it is in columns of its own (issue #384).
	t.Send = nil
	return t, nil
}

func collectTransfers(rows pgx.Rows, err error) ([]domain.Transfer, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTransfer)
}

// ListTransfers returns the user's transfers, newest first.
func (s *Store) ListTransfers(ctx context.Context, userID string) ([]domain.Transfer, error) {
	out, err := collectTransfers(s.pool.Query(ctx, selectTransfers+` WHERE user_id = $1 ORDER BY created_at DESC, id`, userID))
	if err == nil {
		err = loadSends(ctx, s.pool, userID, out)
	}
	if err != nil {
		return nil, fmt.Errorf("list transfers: %w", err)
	}
	return out, nil
}

// GetTransfer returns the user's transfer, or nil.
func (s *Store) GetTransfer(ctx context.Context, userID, id string) (*domain.Transfer, error) {
	out, err := collectTransfers(s.pool.Query(ctx, selectTransfers+` WHERE user_id = $1 AND id::text = $2`, userID, id))
	if err == nil && len(out) > 0 {
		err = loadSends(ctx, s.pool, userID, out)
	}
	if err != nil {
		return nil, fmt.Errorf("get transfer: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return &out[0], nil
}

// ChangeTransfers runs change over the user's transfers under the user's lock.
func (s *Store) ChangeTransfers(ctx context.Context, userID string,
	change func([]domain.Transfer) ([]domain.Transfer, error)) ([]domain.Transfer, error) {
	var stored []domain.Transfer
	var refused error
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The user's lock is of a new transfer too, which no row lock would hold.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('gembo:transfers:' || $1, 0))`, userID); err != nil {
			return err
		}
		all, err := collectTransfers(tx.Query(ctx, selectTransfers+` WHERE user_id = $1 ORDER BY created_at DESC, id`, userID))
		if err == nil {
			err = loadSends(ctx, tx, userID, all)
		}
		if err != nil {
			return err
		}
		changed, err := change(all)
		if err != nil {
			refused = err
			return err
		}
		for _, t := range changed {
			t.UserID = userID
			if t.ID == "" {
				if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()`).Scan(&t.ID); err != nil {
					return err
				}
			}
			stripped := t
			stripped.Send = nil
			body, err := json.Marshal(stripped)
			if err != nil {
				return err
			}
			// A transfer is only ever written over by its own user.
			tag, err := tx.Exec(ctx, `
				INSERT INTO transfers AS stored (id, user_id, status, body, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, body = EXCLUDED.body, updated_at = EXCLUDED.updated_at
				WHERE stored.user_id = EXCLUDED.user_id`, t.ID, userID, t.Status, body, t.CreatedAt, t.UpdatedAt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return errors.New("not the user's transfer")
			}
			if t.Send != nil {
				if err := saveSend(ctx, tx, userID, t); err != nil {
					return err
				}
			}
			stored = append(stored, t)
		}
		return nil
	})
	switch {
	case refused != nil:
		return nil, refused
	case err != nil:
		return nil, fmt.Errorf("change transfers: %w", err)
	}
	return stored, nil
}

// UsersWithOpenTransfers returns the users who have a transfer to follow.
func (s *Store) UsersWithOpenTransfers(ctx context.Context) ([]string, error) {
	// A move Gembo sent is followed for a day more, so that what the venues list
	// of it is put on it.
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT user_id::text FROM transfers
		WHERE status IN ('waiting', 'sent') OR send_state IS NOT NULL AND created_at > now() - interval '24 hours'`)
	if err != nil {
		return nil, fmt.Errorf("list users with open transfers: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list users with open transfers: %w", err)
	}
	return out, nil
}

// ListRebalanceSettings returns the user's targets.
func (s *Store) ListRebalanceSettings(ctx context.Context, userID string) ([]domain.RebalanceSettings, error) {
	rows, err := s.pool.Query(ctx, `SELECT body FROM rebalance_settings WHERE user_id = $1 ORDER BY coin`, userID)
	if err != nil {
		return nil, fmt.Errorf("list rebalance settings: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.RebalanceSettings, error) {
		var body []byte
		var set domain.RebalanceSettings
		if err := row.Scan(&body); err != nil {
			return set, err
		}
		err := json.Unmarshal(body, &set)
		set.UserID = userID
		return set, err
	})
	if err != nil {
		return nil, fmt.Errorf("list rebalance settings: %w", err)
	}
	return out, nil
}

// SetRebalanceSettings stores the user's targets of a coin.
func (s *Store) SetRebalanceSettings(ctx context.Context, set domain.RebalanceSettings) error {
	body, err := json.Marshal(set)
	if err != nil {
		return fmt.Errorf("set rebalance settings: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO rebalance_settings (user_id, coin, body, updated_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id, coin) DO UPDATE SET body = EXCLUDED.body, updated_at = EXCLUDED.updated_at`,
		set.UserID, set.Coin, body, set.UpdatedAt); err != nil {
		return fmt.Errorf("set rebalance settings: %w", err)
	}
	return nil
}

// DeleteRebalanceSettings removes the user's targets of a coin.
func (s *Store) DeleteRebalanceSettings(ctx context.Context, userID, coin string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM rebalance_settings WHERE user_id = $1 AND coin = $2`, userID, coin)
	if err != nil {
		return false, fmt.Errorf("delete rebalance settings: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
