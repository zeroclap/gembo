package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var (
	_ store.WorkWatchStore   = (*Store)(nil)
	_ store.RuleWarningStore = (*Store)(nil)
)

// ListWorkWatches returns what was told of these work orders.
func (s *Store) ListWorkWatches(ctx context.Context, orderIDs []string) ([]domain.WorkWatch, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT work_order_id, user_id, state FROM work_order_watch WHERE work_order_id = ANY($1::uuid[])`, orderIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres list work watches: %w", err)
	}
	defer rows.Close()
	var out []domain.WorkWatch
	for rows.Next() {
		var (
			w     domain.WorkWatch
			state []byte
		)
		if err := rows.Scan(&w.WorkOrderID, &w.UserID, &state); err != nil {
			return nil, fmt.Errorf("postgres scan work watch: %w", err)
		}
		if err := json.Unmarshal(state, &w.State); err != nil {
			return nil, fmt.Errorf("postgres decode work watch %s: %w", w.WorkOrderID, err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list work watches: %w", err)
	}
	return out, nil
}

// SaveWorkWatch stores w and raises ns in one transaction.
func (s *Store) SaveWorkWatch(ctx context.Context, w domain.WorkWatch, ns ...domain.Notification) error {
	state, err := json.Marshal(w.State)
	if err != nil {
		return fmt.Errorf("postgres encode work watch: %w", err)
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, n := range ns {
			if _, err := insertNotification(ctx, tx, n); err != nil {
				return fmt.Errorf("%s: %w", n.Topic, err)
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO work_order_watch (work_order_id, user_id, state) VALUES ($1, $2, $3)
			ON CONFLICT (work_order_id) DO UPDATE SET state = EXCLUDED.state, updated_at = NOW()`,
			w.WorkOrderID, w.UserID, state)
		return err
	})
	if err != nil {
		return fmt.Errorf("postgres save work watch: %w", err)
	}
	return nil
}

// ListRuleWarningDistances returns the distances of those of these users who
// have set any.
func (s *Store) ListRuleWarningDistances(ctx context.Context, userIDs []string) (map[string]domain.RuleWarningDistances, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id, funding_apr_pct, spread_pct FROM rule_warning_distances
		WHERE user_id = ANY($1::uuid[])`, userIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres list rule warning distances: %w", err)
	}
	defer rows.Close()
	out := map[string]domain.RuleWarningDistances{}
	for rows.Next() {
		var (
			userID string
			d      domain.RuleWarningDistances
		)
		if err := rows.Scan(&userID, &d.FundingAPRPct, &d.SpreadPct); err != nil {
			return nil, fmt.Errorf("postgres scan rule warning distances: %w", err)
		}
		out[userID] = d
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list rule warning distances: %w", err)
	}
	return out, nil
}

// GetRuleWarningDistances returns the user's distances, null when none is set.
func (s *Store) GetRuleWarningDistances(ctx context.Context, userID string) (domain.RuleWarningDistances, error) {
	var d domain.RuleWarningDistances
	err := s.pool.QueryRow(ctx,
		`SELECT funding_apr_pct, spread_pct FROM rule_warning_distances WHERE user_id = $1`, userID).
		Scan(&d.FundingAPRPct, &d.SpreadPct)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.RuleWarningDistances{}, fmt.Errorf("postgres get rule warning distances: %w", err)
	}
	return d, nil
}

// SetRuleWarningDistances stores the user's distances; both null is none.
func (s *Store) SetRuleWarningDistances(ctx context.Context, userID string, d domain.RuleWarningDistances) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO rule_warning_distances (user_id, funding_apr_pct, spread_pct) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET funding_apr_pct = EXCLUDED.funding_apr_pct,
			spread_pct = EXCLUDED.spread_pct, updated_at = NOW()`, userID, d.FundingAPRPct, d.SpreadPct)
	if err != nil {
		return fmt.Errorf("postgres set rule warning distances: %w", err)
	}
	return nil
}
