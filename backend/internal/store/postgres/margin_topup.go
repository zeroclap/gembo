package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var (
	_ store.MarginTopUpStore         = (*Store)(nil)
	_ store.MarginTopUpSettingsStore = (*Store)(nil)
)

// ListMarginTopUps returns the opt-ins of the open and partly open positions.
func (s *Store) ListMarginTopUps(ctx context.Context) ([]domain.MarginTopUp, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.position_id, t.user_id, t.trigger_pct, t.target_pct, t.set_at
		FROM margin_topups t JOIN positions p ON p.id = t.position_id AND p.user_id = t.user_id
		WHERE p.status = ANY($1)
		ORDER BY t.set_at, t.position_id`,
		[]string{string(domain.PositionStatusOpen), string(domain.PositionStatusPartiallyOpen)})
	if err != nil {
		return nil, fmt.Errorf("postgres list margin top-ups: %w", err)
	}
	defer rows.Close()
	var out []domain.MarginTopUp
	for rows.Next() {
		var m domain.MarginTopUp
		if err := rows.Scan(&m.PositionID, &m.UserID, &m.TriggerPct, &m.TargetPct, &m.SetAt); err != nil {
			return nil, fmt.Errorf("postgres scan margin top-up: %w", err)
		}
		m.SetAt = m.SetAt.UTC()
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list margin top-ups: %w", err)
	}
	return out, nil
}

// GetMarginTopUp returns a user's position's opt-in, or nil.
func (s *Store) GetMarginTopUp(ctx context.Context, userID, positionID string) (*domain.MarginTopUp, error) {
	m := domain.MarginTopUp{PositionID: positionID, UserID: userID}
	err := s.pool.QueryRow(ctx, `SELECT trigger_pct, target_pct, set_at FROM margin_topups
		WHERE position_id = $1 AND user_id = $2`, positionID, userID).Scan(&m.TriggerPct, &m.TargetPct, &m.SetAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get margin top-up: %w", err)
	}
	m.SetAt = m.SetAt.UTC()
	return &m, nil
}

// SetMarginTopUp switches a position's opt-in on, or changes it.
func (s *Store) SetMarginTopUp(ctx context.Context, m *domain.MarginTopUp) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO margin_topups (position_id, user_id, trigger_pct, target_pct)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (position_id) DO UPDATE SET
			trigger_pct = EXCLUDED.trigger_pct, target_pct = EXCLUDED.target_pct, set_at = NOW()
		WHERE margin_topups.user_id = EXCLUDED.user_id
		RETURNING set_at`, m.PositionID, m.UserID, m.TriggerPct, m.TargetPct).Scan(&m.SetAt)
	if err != nil {
		return fmt.Errorf("postgres set margin top-up: %w", err)
	}
	m.SetAt = m.SetAt.UTC()
	return nil
}

// DeleteMarginTopUp switches a position's opt-in off and forgets what was told.
func (s *Store) DeleteMarginTopUp(ctx context.Context, userID, positionID string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM margin_topups WHERE position_id = $1 AND user_id = $2`,
		positionID, userID)
	if err != nil {
		return false, fmt.Errorf("postgres delete margin top-up: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListMarginTopUpStates returns what is kept of the legs of these positions.
func (s *Store) ListMarginTopUpStates(ctx context.Context, positionIDs []string) ([]domain.MarginTopUpState, error) {
	rows, err := s.pool.Query(ctx, `SELECT position_id, user_id, leg, reason, since, told, clear_since
		FROM margin_topup_state WHERE position_id = ANY($1::uuid[])`, positionIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres list margin top-up states: %w", err)
	}
	defer rows.Close()
	var out []domain.MarginTopUpState
	for rows.Next() {
		var (
			st   domain.MarginTopUpState
			told []string
		)
		if err := rows.Scan(&st.PositionID, &st.UserID, &st.Leg, &st.Reason, &st.Since, &told, &st.ClearSince); err != nil {
			return nil, fmt.Errorf("postgres scan margin top-up state: %w", err)
		}
		for _, r := range told {
			st.Told = append(st.Told, domain.TopUpBlock(r))
		}
		for _, at := range []*time.Time{st.Since, st.ClearSince} {
			if at != nil {
				*at = at.UTC()
			}
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list margin top-up states: %w", err)
	}
	return out, nil
}

// SaveMarginTopUpState stores st and appends events in one transaction.
func (s *Store) SaveMarginTopUpState(ctx context.Context, st domain.MarginTopUpState, events ...domain.DealEvent) error {
	told := make([]string, len(st.Told))
	for i, r := range st.Told {
		told[i] = string(r)
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// From the opt-in, so that one switched off meanwhile stores nothing.
		tag, err := tx.Exec(ctx, `
			INSERT INTO margin_topup_state (position_id, leg, user_id, reason, since, told, clear_since)
			SELECT position_id, $2, user_id, $3, $4, $5, $6 FROM margin_topups WHERE position_id = $1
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
		return fmt.Errorf("postgres save margin top-up state: %w", err)
	}
	return nil
}

// AutoMarginSince sums the automatic transfers since a time that did not fail,
// of one leg of a position and of one account.
func (s *Store) AutoMarginSince(ctx context.Context, positionID, leg, credentialID string, since time.Time) (
	ofLeg, ofAccount decimal.Decimal, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount) FILTER (WHERE position_id = $1 AND leg = $2), 0),
		       COALESCE(SUM(amount) FILTER (WHERE credential_id = $3), 0)
		FROM margin_transfers
		WHERE source = 'auto' AND state <> 'failed' AND requested_at >= $4
			AND (position_id = $1 OR credential_id = $3)`,
		positionID, leg, credentialID, since).Scan(&ofLeg, &ofAccount)
	if err != nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("postgres sum automatic top-ups: %w", err)
	}
	return ofLeg, ofAccount, nil
}
