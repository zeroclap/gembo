package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var _ store.OrderGuardStore = (*Store)(nil)

// KillSwitch reads the order guard's persisted halt.
func (s *Store) KillSwitch(ctx context.Context) (domain.KillSwitch, error) {
	var (
		ks    domain.KillSwitch
		since *time.Time
	)
	err := s.pool.QueryRow(ctx, `SELECT halted, halt_reason, halted_at FROM order_guard WHERE id = 1`).
		Scan(&ks.Halted, &ks.Reason, &since)
	if err != nil {
		return domain.KillSwitch{}, fmt.Errorf("postgres read kill switch: %w", err)
	}
	if since != nil {
		ks.Since = since.UTC()
	}
	return ks, nil
}

// SetKillSwitch halts or resumes. Halting again keeps the time of the first halt.
func (s *Store) SetKillSwitch(ctx context.Context, halted bool, reason string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE order_guard SET
			halted_at   = CASE WHEN NOT $1 THEN NULL WHEN halted THEN halted_at ELSE now() END,
			halted      = $1,
			halt_reason = CASE WHEN $1 THEN $2 ELSE '' END
		WHERE id = 1`, halted, reason)
	if err != nil {
		return fmt.Errorf("postgres set kill switch: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("postgres set kill switch: the order_guard row is missing")
	}
	return nil
}

// AddRealizedPnL records the price P&L of one reduce-only fill.
func (s *Store) AddRealizedPnL(ctx context.Context, r domain.RealizedPnL) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO order_guard_realized_pnl (position_id, exchange_id, leg, pnl, realized_at)
		VALUES ($1, $2, $3, $4, $5)`,
		r.PositionID, r.ExchangeID, r.Leg, r.PnL, r.At)
	if err != nil {
		return fmt.Errorf("postgres add realized pnl: %w", err)
	}
	return nil
}

// RealizedPnLSince sums the realized P&L from since on.
func (s *Store) RealizedPnLSince(ctx context.Context, since time.Time) (decimal.Decimal, error) {
	var sum decimal.Decimal
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(pnl), 0) FROM order_guard_realized_pnl WHERE realized_at >= $1`, since).Scan(&sum)
	if err != nil {
		return decimal.Zero, fmt.Errorf("postgres sum realized pnl: %w", err)
	}
	return sum, nil
}

// SaveOrderGuardSettings stores the settings position-manager enforces.
func (s *Store) SaveOrderGuardSettings(ctx context.Context, settings json.RawMessage) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE order_guard SET settings = $1, settings_at = now() WHERE id = 1`, settings)
	if err != nil {
		return fmt.Errorf("postgres save order guard settings: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("postgres save order guard settings: the order_guard row is missing")
	}
	return nil
}

// OrderGuardSettings returns the stored settings and when they were stored.
// Both are zero until position-manager has started once.
func (s *Store) OrderGuardSettings(ctx context.Context) (json.RawMessage, time.Time, error) {
	var (
		settings json.RawMessage
		at       *time.Time
	)
	err := s.pool.QueryRow(ctx, `SELECT settings, settings_at FROM order_guard WHERE id = 1`).Scan(&settings, &at)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("postgres read order guard settings: %w", err)
	}
	if at == nil {
		return settings, time.Time{}, nil
	}
	return settings, at.UTC(), nil
}
