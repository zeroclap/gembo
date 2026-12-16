package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var _ store.PnLStore = (*Store)(nil)

// SaveFill stores a venue trade once, adding a fee price it lacked.
func (s *Store) SaveFill(ctx context.Context, f *domain.Fill) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO fills (
			user_id, position_id, order_id, exchange_id, exchange_order_id, trade_id,
			symbol, side, leg, action, price, qty, contract_size,
			fee_cost, fee_currency, liquidity, fee_price, fee_price_source, filled_at, raw
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
		ON CONFLICT (user_id, exchange_id, symbol, trade_id) DO UPDATE
			SET fee_price = EXCLUDED.fee_price, fee_price_source = EXCLUDED.fee_price_source
			WHERE fills.fee_price IS NULL AND EXCLUDED.fee_price IS NOT NULL`,
		f.UserID, f.PositionID, nullableString(f.OrderID), f.ExchangeID, f.ExchangeOrderID, f.TradeID,
		f.Symbol, f.Side, f.Leg, f.Action, f.Price, f.Qty, f.ContractSize,
		f.FeeCost, f.FeeCurrency, f.Liquidity, decimalToNullable(f.FeePrice), f.FeePriceSource,
		f.FilledAt, nullableJSON(f.Raw),
	)
	if err != nil {
		return fmt.Errorf("postgres save fill: %w", err)
	}
	return nil
}

// ListFills returns a position's fills, oldest first.
func (s *Store) ListFills(ctx context.Context, userID, positionID string) ([]domain.Fill, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT
			id, user_id, position_id, COALESCE(order_id::text, ''), exchange_id, exchange_order_id, trade_id,
			symbol, side, leg, action, price, qty, contract_size,
			fee_cost, fee_currency, liquidity, COALESCE(fee_price, 0), fee_price_source, filled_at, raw, created_at
		FROM fills
		WHERE user_id = $1 AND position_id = $2
		ORDER BY filled_at ASC, trade_id ASC`, userID, positionID,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres list fills: %w", err)
	}
	defer rows.Close()

	fills := []domain.Fill{}
	for rows.Next() {
		var f domain.Fill
		var raw []byte
		if err := rows.Scan(
			&f.ID, &f.UserID, &f.PositionID, &f.OrderID, &f.ExchangeID, &f.ExchangeOrderID, &f.TradeID,
			&f.Symbol, &f.Side, &f.Leg, &f.Action, &f.Price, &f.Qty, &f.ContractSize,
			&f.FeeCost, &f.FeeCurrency, &f.Liquidity, &f.FeePrice, &f.FeePriceSource, &f.FilledAt, &raw, &f.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("postgres scan fill: %w", err)
		}
		f.Raw = raw
		fills = append(fills, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list fills: %w", err)
	}
	return fills, nil
}

// ClaimedTrades returns the venue order IDs and trade IDs of one venue and
// symbol that already belong to a position of the user.
func (s *Store) ClaimedTrades(ctx context.Context, userID, exchangeID, symbol string) (map[string]bool, map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT TRUE, exchange_order_id FROM orders
		WHERE user_id = $1 AND exchange_id = $2 AND symbol = $3 AND exchange_order_id IS NOT NULL
		UNION ALL
		SELECT FALSE, trade_id FROM fills
		WHERE user_id = $1 AND exchange_id = $2 AND symbol = $3`, userID, exchangeID, symbol,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("postgres claimed trades: %w", err)
	}
	defer rows.Close()

	orderIDs, tradeIDs := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var isOrder bool
		var id string
		if err := rows.Scan(&isOrder, &id); err != nil {
			return nil, nil, fmt.Errorf("postgres scan claimed trade: %w", err)
		}
		if isOrder {
			orderIDs[id] = true
		} else {
			tradeIDs[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("postgres claimed trades: %w", err)
	}
	return orderIDs, tradeIDs, nil
}

// PositionOffer returns the offer the position's deal holds, and nil when the
// position is not there or has no deal.
func (s *Store) PositionOffer(ctx context.Context, userID, positionID string) (*domain.Offer, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT d.offer_at_create
		FROM positions p JOIN deals d ON d.id = p.deal_id AND d.user_id = p.user_id
		WHERE p.user_id = $1 AND p.id = $2`, userID, positionID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres position offer: %w", err)
	}
	var offer domain.Offer
	if err := json.Unmarshal(raw, &offer); err != nil {
		return nil, fmt.Errorf("postgres decode the offer of position %s: %w", positionID, err)
	}
	return &offer, nil
}

// SavePositionPnL stores a position's P&L, replacing what was there unless it
// was computed later.
func (s *Store) SavePositionPnL(ctx context.Context, userID string, r *domain.PositionPnL) error {
	report, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("postgres encode position pnl: %w", err)
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO position_pnl (position_id, user_id, complete, status, report, computed_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (position_id) DO UPDATE
			SET complete = EXCLUDED.complete, status = EXCLUDED.status,
				report = EXCLUDED.report, computed_at = EXCLUDED.computed_at
			WHERE position_pnl.computed_at <= EXCLUDED.computed_at`,
		r.PositionID, userID, r.Complete, r.Status, report, r.ComputedAt,
	)
	if err != nil {
		return fmt.Errorf("postgres save position pnl: %w", err)
	}
	return nil
}

// ListPositionPnL returns the stored P&L of every position of a user.
func (s *Store) ListPositionPnL(ctx context.Context, userID string) ([]domain.PositionPnL, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT report FROM position_pnl WHERE user_id = $1 ORDER BY position_id`, userID)
	if err != nil {
		return nil, fmt.Errorf("postgres list position pnl: %w", err)
	}
	defer rows.Close()

	reports := []domain.PositionPnL{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("postgres scan position pnl: %w", err)
		}
		var r domain.PositionPnL
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("postgres decode position pnl: %w", err)
		}
		reports = append(reports, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list position pnl: %w", err)
	}
	return reports, nil
}

// PositionsNeedingPnL returns the positions changed since the given time whose
// stored P&L is missing, incomplete or of an earlier status.
func (s *Store) PositionsNeedingPnL(ctx context.Context, since time.Time) ([]domain.PositionRef, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.user_id, p.id
		FROM positions p
		LEFT JOIN position_pnl r ON r.position_id = p.id
		WHERE p.updated_at >= $1
			AND (r.position_id IS NULL OR NOT r.complete OR r.status <> p.status)
			AND EXISTS (SELECT 1 FROM orders o WHERE o.position_id = p.id AND o.exchange_order_id IS NOT NULL)
		ORDER BY p.updated_at ASC`, since,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres positions needing pnl: %w", err)
	}
	defer rows.Close()

	var refs []domain.PositionRef
	for rows.Next() {
		var ref domain.PositionRef
		if err := rows.Scan(&ref.UserID, &ref.PositionID); err != nil {
			return nil, fmt.Errorf("postgres scan position ref: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres positions needing pnl: %w", err)
	}
	return refs, nil
}
