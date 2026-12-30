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
	_ store.RiskWatchStore        = (*Store)(nil)
	_ store.LiquidationLevelStore = (*Store)(nil)
)

// ListLegWatches returns what is kept of the legs of these positions.
func (s *Store) ListLegWatches(ctx context.Context, positionIDs []string) ([]domain.LegWatch, error) {
	rows, err := s.pool.Query(ctx, `SELECT position_id, user_id, leg, level, episode, clear_since, unknown_since,
		unknown_told, known_since FROM position_risk_watch WHERE position_id = ANY($1::uuid[])`, positionIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres list leg watches: %w", err)
	}
	defer rows.Close()
	var out []domain.LegWatch
	for rows.Next() {
		var w domain.LegWatch
		if err := rows.Scan(&w.PositionID, &w.UserID, &w.Leg, &w.Level, &w.Episode, &w.ClearSince, &w.UnknownSince,
			&w.UnknownTold, &w.KnownSince); err != nil {
			return nil, fmt.Errorf("postgres scan leg watch: %w", err)
		}
		for _, at := range []*time.Time{w.ClearSince, w.UnknownSince, w.KnownSince} {
			if at != nil {
				*at = at.UTC()
			}
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list leg watches: %w", err)
	}
	return out, nil
}

// ListLiquidationLevels returns the levels of those of these users who have set their
// own.
func (s *Store) ListLiquidationLevels(ctx context.Context, userIDs []string) (map[string]domain.LiquidationLevels, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT user_id, warn_pct, urgent_pct FROM liquidation_levels WHERE user_id = ANY($1::uuid[])`, userIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres list liquidation levels: %w", err)
	}
	defer rows.Close()
	out := map[string]domain.LiquidationLevels{}
	for rows.Next() {
		var (
			userID string
			l      domain.LiquidationLevels
		)
		if err := rows.Scan(&userID, &l.WarnPct, &l.UrgentPct); err != nil {
			return nil, fmt.Errorf("postgres scan liquidation levels: %w", err)
		}
		out[userID] = l
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list liquidation levels: %w", err)
	}
	return out, nil
}

// SaveLegWatch stores w and raises ns in one transaction.
func (s *Store) SaveLegWatch(ctx context.Context, w domain.LegWatch, ns ...domain.Notification) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, n := range ns {
			if _, err := insertNotification(ctx, tx, n); err != nil {
				return fmt.Errorf("%s: %w", n.Topic, err)
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO position_risk_watch (position_id, leg, user_id, level, episode, clear_since, unknown_since,
				unknown_told, known_since)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (position_id, leg) DO UPDATE SET
				level = EXCLUDED.level, episode = EXCLUDED.episode, clear_since = EXCLUDED.clear_since,
				unknown_since = EXCLUDED.unknown_since, unknown_told = EXCLUDED.unknown_told,
				known_since = EXCLUDED.known_since, updated_at = NOW()`,
			w.PositionID, w.Leg, w.UserID, w.Level, w.Episode, w.ClearSince, w.UnknownSince, w.UnknownTold, w.KnownSince)
		return err
	})
	if err != nil {
		return fmt.Errorf("postgres save leg watch: %w", err)
	}
	return nil
}

// GetLiquidationLevels returns the user's levels, or nil when the user has set none.
func (s *Store) GetLiquidationLevels(ctx context.Context, userID string) (*domain.LiquidationLevels, error) {
	var l domain.LiquidationLevels
	err := s.pool.QueryRow(ctx, `SELECT warn_pct, urgent_pct FROM liquidation_levels WHERE user_id = $1`, userID).
		Scan(&l.WarnPct, &l.UrgentPct)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get liquidation levels: %w", err)
	}
	return &l, nil
}

// SetLiquidationLevels stores the user's levels.
func (s *Store) SetLiquidationLevels(ctx context.Context, userID string, l domain.LiquidationLevels) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO liquidation_levels (user_id, warn_pct, urgent_pct) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET warn_pct = EXCLUDED.warn_pct, urgent_pct = EXCLUDED.urgent_pct,
			updated_at = NOW()`, userID, l.WarnPct, l.UrgentPct)
	if err != nil {
		return fmt.Errorf("postgres set liquidation levels: %w", err)
	}
	return nil
}
