package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var (
	_ store.MarginCloseStore         = (*Store)(nil)
	_ store.MarginCloseSettingsStore = (*Store)(nil)
)

// ListMarginCloses returns the opt-ins of the open and partly open positions.
func (s *Store) ListMarginCloses(ctx context.Context) ([]domain.MarginClose, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.position_id, c.user_id, c.close_pct, c.set_at
		FROM margin_closes c JOIN positions p ON p.id = c.position_id AND p.user_id = c.user_id
		WHERE p.status = ANY($1)
		ORDER BY c.set_at, c.position_id`,
		[]string{string(domain.PositionStatusOpen), string(domain.PositionStatusPartiallyOpen)})
	if err != nil {
		return nil, fmt.Errorf("postgres list margin closes: %w", err)
	}
	defer rows.Close()
	var out []domain.MarginClose
	for rows.Next() {
		var m domain.MarginClose
		if err := rows.Scan(&m.PositionID, &m.UserID, &m.ClosePct, &m.SetAt); err != nil {
			return nil, fmt.Errorf("postgres scan margin close: %w", err)
		}
		m.SetAt = m.SetAt.UTC()
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list margin closes: %w", err)
	}
	return out, nil
}

// GetMarginClose returns a user's position's opt-in, or nil.
func (s *Store) GetMarginClose(ctx context.Context, userID, positionID string) (*domain.MarginClose, error) {
	m := domain.MarginClose{PositionID: positionID, UserID: userID}
	err := s.pool.QueryRow(ctx, `SELECT close_pct, set_at FROM margin_closes
		WHERE position_id = $1 AND user_id = $2`, positionID, userID).Scan(&m.ClosePct, &m.SetAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get margin close: %w", err)
	}
	m.SetAt = m.SetAt.UTC()
	return &m, nil
}

// SetMarginClose switches a position's opt-in on, or changes it, and forgets
// what was told under the level it had.
func (s *Store) SetMarginClose(ctx context.Context, m *domain.MarginClose) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO margin_closes (position_id, user_id, close_pct)
			VALUES ($1, $2, $3)
			ON CONFLICT (position_id) DO UPDATE SET close_pct = EXCLUDED.close_pct, set_at = NOW()
			WHERE margin_closes.user_id = EXCLUDED.user_id
			RETURNING set_at`, m.PositionID, m.UserID, m.ClosePct).Scan(&m.SetAt)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM margin_close_state WHERE position_id = $1`, m.PositionID)
		return err
	})
	if err != nil {
		return fmt.Errorf("postgres set margin close: %w", err)
	}
	m.SetAt = m.SetAt.UTC()
	return nil
}

// DeleteMarginClose switches a position's opt-in off and forgets what was told.
func (s *Store) DeleteMarginClose(ctx context.Context, userID, positionID string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM margin_closes WHERE position_id = $1 AND user_id = $2`,
		positionID, userID)
	if err != nil {
		return false, fmt.Errorf("postgres delete margin close: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListMarginCloseStates returns what is kept of the legs of these positions.
func (s *Store) ListMarginCloseStates(ctx context.Context, positionIDs []string) ([]domain.MarginCloseState, error) {
	rows, err := s.pool.Query(ctx, `SELECT position_id, user_id, leg, reason, since, told, clear_since
		FROM margin_close_state WHERE position_id = ANY($1::uuid[])`, positionIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres list margin close states: %w", err)
	}
	defer rows.Close()
	var out []domain.MarginCloseState
	for rows.Next() {
		var (
			st   domain.MarginCloseState
			told []string
		)
		if err := rows.Scan(&st.PositionID, &st.UserID, &st.Leg, &st.Reason, &st.Since, &told, &st.ClearSince); err != nil {
			return nil, fmt.Errorf("postgres scan margin close state: %w", err)
		}
		for _, r := range told {
			st.Told = append(st.Told, domain.CloseBlock(r))
		}
		for _, at := range []*time.Time{st.Since, st.ClearSince} {
			if at != nil {
				*at = at.UTC()
			}
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list margin close states: %w", err)
	}
	return out, nil
}

// SaveMarginCloseState stores st and appends events in one transaction.
func (s *Store) SaveMarginCloseState(ctx context.Context, st domain.MarginCloseState, events ...domain.DealEvent) error {
	told := make([]string, len(st.Told))
	for i, r := range st.Told {
		told[i] = string(r)
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// From the opt-in, so that one switched off meanwhile stores nothing.
		tag, err := tx.Exec(ctx, `
			INSERT INTO margin_close_state (position_id, leg, user_id, reason, since, told, clear_since)
			SELECT position_id, $2, user_id, $3, $4, $5, $6 FROM margin_closes WHERE position_id = $1
			ON CONFLICT (position_id, leg) DO UPDATE SET
				reason = EXCLUDED.reason, since = EXCLUDED.since, told = EXCLUDED.told,
				clear_since = EXCLUDED.clear_since, updated_at = NOW()`,
			st.PositionID, st.Leg, string(st.Reason), st.Since, told, st.ClearSince)
		if err != nil || tag.RowsAffected() == 0 || len(events) == 0 {
			return err
		}
		return appendDealEvents(ctx, tx, events)
	})
	if err != nil {
		return fmt.Errorf("postgres save margin close state: %w", err)
	}
	return nil
}
