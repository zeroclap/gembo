package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var _ store.MarginTransferStore = (*Store)(nil)

const marginTransferColumns = `
	id, user_id, position_id, leg, exchange_id, credential_id, coin, amount, state,
	COALESCE(error, ''), requested_at, sent_at, finished_at, before_read, after_read, source`

func scanMarginTransfer(row interface{ Scan(...any) error }) (*domain.MarginTransfer, error) {
	var t domain.MarginTransfer
	if err := row.Scan(&t.ID, &t.UserID, &t.PositionID, &t.Leg, &t.ExchangeID, &t.CredentialID,
		&t.Coin, &t.Amount, &t.State, &t.Error, &t.RequestedAt, &t.SentAt, &t.FinishedAt,
		&t.Before, &t.After, &t.Source); err != nil {
		return nil, err
	}
	return &t, nil
}

// figures is what was read of a leg as its column holds it, or nil.
func figures(f *domain.MarginFigures) (any, error) {
	if f == nil {
		return nil, nil
	}
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// CreateMarginTransfer stores a requested transfer.
func (s *Store) CreateMarginTransfer(ctx context.Context, t *domain.MarginTransfer) error {
	t.State = domain.MarginTransferRequested
	if t.Source == "" {
		t.Source = domain.MarginByOperator
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO margin_transfers (user_id, position_id, leg, exchange_id, credential_id, coin, amount, state, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, requested_at`,
		t.UserID, t.PositionID, t.Leg, t.ExchangeID, t.CredentialID, t.Coin, t.Amount, t.State, t.Source,
	).Scan(&t.ID, &t.RequestedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "uq_margin_transfers_in_flight" {
		return fmt.Errorf("postgres create margin transfer: %w", store.ErrMarginTransferInFlight)
	}
	if err != nil {
		return fmt.Errorf("postgres create margin transfer: %w", err)
	}
	return nil
}

// GetMarginTransfer returns a user's transfer, or nil.
func (s *Store) GetMarginTransfer(ctx context.Context, userID, id string) (*domain.MarginTransfer, error) {
	t, err := scanMarginTransfer(s.pool.QueryRow(ctx,
		`SELECT `+marginTransferColumns+` FROM margin_transfers WHERE user_id = $1 AND id = $2`, userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get margin transfer: %w", err)
	}
	return t, nil
}

// ListMarginTransfers returns a position's transfers, newest first.
func (s *Store) ListMarginTransfers(ctx context.Context, userID, positionID string) ([]domain.MarginTransfer, error) {
	return s.listMarginTransfers(ctx, `
		WHERE user_id = $1 AND position_id = $2 ORDER BY requested_at DESC, id`, userID, positionID)
}

// ListMarginTransfersInFlight returns every transfer that has not ended.
func (s *Store) ListMarginTransfersInFlight(ctx context.Context) ([]domain.MarginTransfer, error) {
	return s.listMarginTransfers(ctx, `WHERE state IN ('requested', 'sending') ORDER BY requested_at, id`)
}

func (s *Store) listMarginTransfers(ctx context.Context, where string, args ...any) ([]domain.MarginTransfer, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+marginTransferColumns+` FROM margin_transfers `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres list margin transfers: %w", err)
	}
	defer rows.Close()
	var out []domain.MarginTransfer
	for rows.Next() {
		t, err := scanMarginTransfer(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres list margin transfers: %w", err)
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list margin transfers: %w", err)
	}
	return out, nil
}

// StartMarginTransfer claims a requested transfer to send it.
func (s *Store) StartMarginTransfer(ctx context.Context, t *domain.MarginTransfer) (bool, error) {
	before, err := figures(t.Before)
	if err != nil {
		return false, fmt.Errorf("postgres start margin transfer: %w", err)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE margin_transfers SET state = 'sending', sent_at = $2, before_read = $3
		WHERE id = $1 AND state = 'requested'`, t.ID, t.SentAt, before)
	if err != nil {
		return false, fmt.Errorf("postgres start margin transfer: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	t.State = domain.MarginTransferSending
	return true, nil
}

// FinishMarginTransfer ends a transfer, with its note on the position and the
// events of its deal.
func (s *Store) FinishMarginTransfer(ctx context.Context, t *domain.MarginTransfer, events ...domain.DealEvent) (bool, error) {
	after, err := figures(t.After)
	if err != nil {
		return false, fmt.Errorf("postgres finish margin transfer: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("postgres finish margin transfer begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE margin_transfers SET state = $2, error = $3, finished_at = $4, after_read = $5
		WHERE id = $1 AND state IN ('requested', 'sending')`,
		t.ID, t.State, nullableString(t.Error), t.FinishedAt, after)
	if err != nil {
		return false, fmt.Errorf("postgres finish margin transfer: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	// The position's error message and nothing else of it: the rest is written
	// by whoever changes the position, which may be doing so now.
	if note := t.Note(); note != "" {
		_, err = tx.Exec(ctx, `
			UPDATE positions SET error_message = $3, updated_at = NOW()
			WHERE id = $1 AND user_id = $2`, t.PositionID, t.UserID, note)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE positions SET error_message = NULL, updated_at = NOW()
			WHERE id = $1 AND user_id = $2
				AND (error_message LIKE 'margin transfer of % on the ' || $3 || ' leg %'
					OR error_message LIKE '%' || $4 || '%')`, t.PositionID, t.UserID, t.Leg, domain.GuardRefusedText)
	}
	if err != nil {
		return false, fmt.Errorf("postgres finish margin transfer note: %w", err)
	}
	if len(events) > 0 {
		if err := appendDealEvents(ctx, tx, events); err != nil {
			return false, fmt.Errorf("postgres finish margin transfer: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("postgres finish margin transfer commit: %w", err)
	}
	return true, nil
}
