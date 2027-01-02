package postgres

// A user's pause of their own trading (issue #398).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// TradingPause is when the user paused their trading, nil when they have not.
func (s *Store) TradingPause(ctx context.Context, userID string) (*time.Time, error) {
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT paused_at FROM trading_pauses WHERE user_id = $1::uuid`, userID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres read trading pause: %w", err)
	}
	at = at.UTC()
	return &at, nil
}

// PauseTrading pauses the user's trading. A second pause keeps the time of the
// first.
func (s *Store) PauseTrading(ctx context.Context, userID string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO trading_pauses (user_id) VALUES ($1::uuid) ON CONFLICT (user_id) DO NOTHING`, userID)
	if err != nil {
		return fmt.Errorf("postgres pause trading: %w", err)
	}
	return nil
}

// ResumeTrading ends the user's pause, if there is one.
func (s *Store) ResumeTrading(ctx context.Context, userID string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM trading_pauses WHERE user_id = $1::uuid`, userID); err != nil {
		return fmt.Errorf("postgres resume trading: %w", err)
	}
	return nil
}

// WaitingOpens counts the user's armed deals without rules that have not
// expired, and their entries by rules that have not ended or expired.
func (s *Store) WaitingOpens(ctx context.Context, userID string) (domain.WaitingOpens, error) {
	var n domain.WaitingOpens
	err := s.pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM deals d WHERE d.user_id = $1::uuid AND d.state = $2 AND d.expires_at > NOW()
				AND NOT EXISTS (SELECT 1 FROM work_orders w WHERE w.deal_id = d.id)),
			(SELECT COUNT(*) FROM work_orders w WHERE w.user_id = $1::uuid AND w.phase = $3 AND w.state <> $4
				AND (w.entry_terms->>'expires_at')::timestamptz > NOW())`,
		userID, domain.DealStateArmed, domain.WorkEntry, domain.WorkEnded).Scan(&n.Trades, &n.Entries)
	if err != nil {
		return domain.WaitingOpens{}, fmt.Errorf("postgres count waiting opens: %w", err)
	}
	return n, nil
}
