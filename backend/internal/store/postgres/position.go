package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// positionColumns is the shared SELECT column list for positions.
// Every Get/List query must use this exact list and scan order.
const positionColumns = `
	id, user_id, COALESCE(deal_id::text, ''), symbol, status, size_type, requested_size,
	COALESCE(requested_base_qty, 0),
	COALESCE(arbitrage_type, 'funding'),
	COALESCE(entry_spread_pct, 0), COALESCE(target_spread_pct, 0),
	COALESCE(stop_loss_spread_pct, 0), COALESCE(max_hold_duration, 0),
	COALESCE(portion_size, 0), COALESCE(price_min, 0), COALESCE(price_max, 0),
	COALESCE(max_impact_pct, 0), COALESCE(leverage, 1), COALESCE(margin_capital, 0),
	COALESCE(steps_completed, 0), COALESCE(steps_total, 0), COALESCE(stop_reason, ''),
	long_exchange_id, long_credential_id, COALESCE(long_contract_size, 0), COALESCE(long_entry_price, 0), COALESCE(long_filled_qty, 0),
	COALESCE(long_filled_base_qty, 0),
	COALESCE(long_entry_cost, 0), COALESCE(long_entry_fees, 0),
	short_exchange_id, short_credential_id, COALESCE(short_contract_size, 0), COALESCE(short_entry_price, 0), COALESCE(short_filled_qty, 0),
	COALESCE(short_filled_base_qty, 0),
	COALESCE(short_entry_cost, 0), COALESCE(short_entry_fees, 0),
	long_exit_impact_pct, short_exit_impact_pct,
	COALESCE(long_exit_price, 0), COALESCE(long_close_fees, 0),
	COALESCE(short_exit_price, 0), COALESCE(short_close_fees, 0),
	COALESCE(long_mark_price, 0), COALESCE(short_mark_price, 0),
	COALESCE(long_unrealized_pnl, 0), COALESCE(short_unrealized_pnl, 0),
	COALESCE(total_funding_pnl, 0),
	COALESCE(long_liquidation_price, 0), COALESCE(short_liquidation_price, 0),
	COALESCE(long_leverage, 0), COALESCE(short_leverage, 0),
	COALESCE(long_margin_mode, ''), COALESCE(short_margin_mode, ''),
	COALESCE(long_notional, 0), COALESCE(short_notional, 0),
	COALESCE(long_initial_margin, 0), COALESCE(long_maintenance_margin, 0),
	COALESCE(long_margin_ratio, 0), COALESCE(long_collateral, 0),
	COALESCE(short_initial_margin, 0), COALESCE(short_maintenance_margin, 0),
	COALESCE(short_margin_ratio, 0), COALESCE(short_collateral, 0),
	COALESCE(long_adl_quantile, 0), COALESCE(short_adl_quantile, 0),
	long_margin_read_at, short_margin_read_at,
	COALESCE(close_reason, ''),
	liquidations,
	COALESCE(error_message, ''),
	created_at, opened_at, closed_at, updated_at, last_fill_at`

// scanPosition scans a row into a domain.Position using the positionColumns order.
func scanPosition(scanner interface{ Scan(...any) error }) (*domain.Position, error) {
	var p domain.Position
	err := scanner.Scan(
		&p.ID, &p.UserID, &p.DealID, &p.Symbol, &p.Status, &p.SizeType, &p.RequestedSize,
		&p.RequestedBaseQty,
		&p.ArbitrageType,
		&p.EntrySpreadPct, &p.TargetSpreadPct,
		&p.StopLossSpreadPct, &p.MaxHoldDuration,
		&p.PortionSize, &p.PriceMin, &p.PriceMax,
		&p.MaxImpactPct, &p.Leverage, &p.MarginCapital,
		&p.StepsCompleted, &p.StepsTotal, &p.StopReason,
		&p.LongExchangeID, &p.LongCredentialID, &p.LongContractSize, &p.LongEntryPrice, &p.LongFilledQty,
		&p.LongFilledBaseQty,
		&p.LongEntryCost, &p.LongEntryFees,
		&p.ShortExchangeID, &p.ShortCredentialID, &p.ShortContractSize, &p.ShortEntryPrice, &p.ShortFilledQty,
		&p.ShortFilledBaseQty,
		&p.ShortEntryCost, &p.ShortEntryFees,
		&p.LongExitImpactPct, &p.ShortExitImpactPct,
		&p.LongExitPrice, &p.LongCloseFees,
		&p.ShortExitPrice, &p.ShortCloseFees,
		&p.LongMarkPrice, &p.ShortMarkPrice,
		&p.LongUnrealizedPnL, &p.ShortUnrealizedPnL,
		&p.TotalFundingPnL,
		&p.LongLiquidationPrice, &p.ShortLiquidationPrice,
		&p.LongLeverage, &p.ShortLeverage,
		&p.LongMarginMode, &p.ShortMarginMode,
		&p.LongNotional, &p.ShortNotional,
		&p.LongInitialMargin, &p.LongMaintenanceMargin, &p.LongMarginRatio, &p.LongCollateral,
		&p.ShortInitialMargin, &p.ShortMaintenanceMargin, &p.ShortMarginRatio, &p.ShortCollateral,
		&p.LongAdlQuantile, &p.ShortAdlQuantile,
		&p.LongMarginReadAt, &p.ShortMarginReadAt,
		&p.CloseReason,
		&p.Liquidations,
		&p.ErrorMessage,
		&p.CreatedAt, &p.OpenedAt, &p.ClosedAt, &p.UpdatedAt,
		&p.LastFillAt,
	)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// insertPosition inserts a position of a deal and populates p.ID and its times.
func insertPosition(ctx context.Context, q pgx.Tx, p *domain.Position) error {
	row := q.QueryRow(ctx, `
		INSERT INTO positions (
			user_id, symbol, status, size_type, requested_size, requested_base_qty,
			arbitrage_type, entry_spread_pct, target_spread_pct,
			stop_loss_spread_pct, max_hold_duration,
			portion_size, price_min, price_max, max_impact_pct,
			leverage, margin_capital, steps_total,
			long_exchange_id, long_credential_id, short_exchange_id, short_credential_id,
			long_contract_size, short_contract_size,
			deal_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		RETURNING id, created_at, updated_at`,
		p.UserID, p.Symbol, p.Status, p.SizeType, p.RequestedSize, decimalToNullable(p.RequestedBaseQty),
		p.ArbitrageType, decimalToNullable(p.EntrySpreadPct),
		decimalToNullable(p.TargetSpreadPct), decimalToNullable(p.StopLossSpreadPct),
		nullableInt64(p.MaxHoldDuration),
		decimalToNullable(p.PortionSize), decimalToNullable(p.PriceMin),
		decimalToNullable(p.PriceMax), decimalToNullable(p.MaxImpactPct),
		p.Leverage, decimalToNullable(p.MarginCapital), p.StepsTotal,
		p.LongExchangeID, p.LongCredentialID, p.ShortExchangeID, p.ShortCredentialID,
		decimalToNullable(p.LongContractSize), decimalToNullable(p.ShortContractSize),
		p.DealID,
	)
	if err := row.Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return fmt.Errorf("postgres create position: %w", err)
	}
	return nil
}

// GetPosition retrieves a position by ID.
func (s *Store) GetPosition(ctx context.Context, userID, id string) (*domain.Position, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+positionColumns+` FROM positions WHERE user_id = $1 AND id = $2`, userID, id,
	)
	p, err := scanPosition(row)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get position: %w", err)
	}
	return p, nil
}

// ListPositions returns positions matching the given filter, ordered by created_at desc.
func (s *Store) ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	query := `SELECT ` + positionColumns + ` FROM positions WHERE 1=1`

	args := []interface{}{}
	argIdx := 1

	if len(f.Status) > 0 {
		query += fmt.Sprintf(" AND status = ANY($%d)", argIdx)
		args = append(args, f.Status)
		argIdx++
	}
	if f.UserID != "" {
		query += fmt.Sprintf(" AND user_id = $%d", argIdx)
		args = append(args, f.UserID)
		argIdx++
	}
	if f.Symbol != "" {
		query += fmt.Sprintf(" AND symbol = $%d", argIdx)
		args = append(args, f.Symbol)
		argIdx++
	}

	query += " ORDER BY created_at DESC"

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres list positions: %w", err)
	}
	defer rows.Close()

	var positions []domain.Position
	for rows.Next() {
		p, err := scanPosition(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres scan position: %w", err)
		}
		positions = append(positions, *p)
	}

	if positions == nil {
		positions = []domain.Position{}
	}
	return positions, nil
}

// wholeLegLiquidated is true of a row of positions whose venue took all of a
// leg (issue #221).
const wholeLegLiquidated = `COALESCE(liquidations @> '[{"whole": true}]', FALSE)`

// updatePositionSQL writes a position's mutable fields; updatePositionArgs are
// its parameters, $1 to $51. It does not write liquidations, which
// RecordLiquidation alone does, and reads it: a closed position that had a leg
// taken whole is closed as liquidated, whatever the writer read before.
const updatePositionSQL = `
		UPDATE positions SET
			status = $3,
			requested_base_qty = $4,
			long_contract_size = $5, short_contract_size = $6,
			long_entry_price = $7, long_filled_qty = $8, long_filled_base_qty = $9, long_entry_cost = $10, long_entry_fees = $11,
			short_entry_price = $12, short_filled_qty = $13, short_filled_base_qty = $14, short_entry_cost = $15, short_entry_fees = $16,
			long_exit_price = $17, long_close_fees = $18,
			short_exit_price = $19, short_close_fees = $20,
			long_mark_price = $21, short_mark_price = $22,
			long_unrealized_pnl = $23, short_unrealized_pnl = $24,
			total_funding_pnl = $25,
			long_liquidation_price = $26, short_liquidation_price = $27,
			long_leverage = $28, short_leverage = $29,
			long_margin_mode = $30, short_margin_mode = $31,
			long_notional = $32, short_notional = $33,
			long_initial_margin = $34, long_maintenance_margin = $35,
			long_margin_ratio = $36, long_collateral = $37,
			short_initial_margin = $38, short_maintenance_margin = $39,
			short_margin_ratio = $40, short_collateral = $41,
			close_reason = CASE WHEN $3 = '` + string(domain.PositionStatusClosed) + `' AND ` + wholeLegLiquidated + `
				THEN '` + string(domain.CloseReasonLiquidated) + `' ELSE $42 END,
			error_message = $43,
			opened_at = $44, closed_at = $45,
			steps_completed = $46, stop_reason = $47,
			long_adl_quantile = $48, short_adl_quantile = $49,
			long_exit_impact_pct = $50, short_exit_impact_pct = $51,
			long_margin_read_at = $52, short_margin_read_at = $53,
			last_fill_at = CASE WHEN COALESCE($8::numeric, 0) > COALESCE(long_filled_qty, 0)
					OR COALESCE($13::numeric, 0) > COALESCE(short_filled_qty, 0)
				THEN $54::timestamptz ELSE last_fill_at END,
			updated_at = NOW()
		WHERE id = $1 AND user_id = $2`

// updateWithEventsSQL is updatePositionSQL with the state of the deal and the
// events of the change in the same statement, so that they are written together
// or not at all, in one round trip. $55 is the deal's state, $56 the events.
// A closed deal ends for the position's close reason as it was stored, and the
// event of the close states that one too. Its end time is $45, the closing time.
//
// A deal whose position fails with a not_sent event ends refused (issue #215): a
// check stopped the open before any order. A failure after an order was sent
// records no not_sent, and one that had to undo a leg has a rollback. A later
// write of the failed position keeps the reason.
// workEndReason is why a work order ends with its position.
const workEndReason = `COALESCE(NULLIF((SELECT close_reason FROM u), ''), $55::text)`

const updateWithEventsSQL = `WITH u AS (` + updatePositionSQL + ` RETURNING id, deal_id, user_id, close_reason
), d AS (
	UPDATE deals SET
		state = $55,
		ended_at = CASE WHEN $55 IN ('closed', 'failed') THEN COALESCE(ended_at, $45, NOW()) END,
		end_reason = CASE
			WHEN $55 = 'closed' THEN (SELECT close_reason FROM u)
			WHEN $55 = 'failed' THEN COALESCE(end_reason, CASE
				WHEN $56::jsonb @> '[{"kind":"` + string(domain.EventNotSent) + `"}]'
					AND NOT $56::jsonb @> '[{"kind":"` + string(domain.EventRollback) + `"}]'
				THEN '` + domain.DealEndRefused + `' END)
		END
	WHERE id = (SELECT deal_id FROM u)
), w AS (
	-- Whatever closes the position ends its work order (issue #362). While it
	-- is closing the entry stops, and the exit rules stay: a close that does not
	-- complete puts the position back.
	UPDATE work_orders SET
		phase = CASE WHEN $55 = 'exiting' AND exit_terms IS NOT NULL THEN 'exit' ELSE phase END,
		state = CASE WHEN $55 = 'exiting' AND exit_terms IS NOT NULL THEN 'waiting' ELSE 'ended' END,
		entry_end_reason = CASE WHEN phase = 'entry' THEN ` + workEndReason + ` ELSE entry_end_reason END,
		end_reason = CASE WHEN $55 = 'exiting' AND exit_terms IS NOT NULL THEN end_reason ELSE ` + workEndReason + ` END,
		ended_at = CASE WHEN $55 = 'exiting' AND exit_terms IS NOT NULL THEN NULL ELSE NOW() END,
		hold_reason = '', hold_detail = '', updated_at = NOW()
	WHERE position_id = (SELECT id FROM u) AND state <> 'ended'
		AND ($55 IN ('closed', 'failed') OR ($55 = 'exiting' AND phase = 'entry'))
)
INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload)
SELECT u.deal_id, u.user_id, u.id, (a.e->>'at')::timestamptz, a.e->>'kind', a.e->'actor', (a.e->>'v')::smallint,
	CASE WHEN a.e->>'kind' = '` + string(domain.EventClosed) + `' AND u.close_reason = '` + string(domain.CloseReasonLiquidated) + `'
		THEN jsonb_set(a.e->'payload', '{close_reason}', to_jsonb(u.close_reason))
		ELSE a.e->'payload' END
FROM u CROSS JOIN LATERAL jsonb_array_elements($56::jsonb) WITH ORDINALITY AS a(e, n)
WHERE u.deal_id IS NOT NULL
ORDER BY a.n`

func updatePositionArgs(p *domain.Position) []any {
	return []any{
		p.ID, p.UserID,
		p.Status,
		decimalToNullable(p.RequestedBaseQty),
		decimalToNullable(p.LongContractSize), decimalToNullable(p.ShortContractSize),
		decimalToNullable(p.LongEntryPrice), decimalToNullable(p.LongFilledQty), decimalToNullable(p.LongFilledBaseQty),
		decimalToNullable(p.LongEntryCost), decimalToNullable(p.LongEntryFees),
		decimalToNullable(p.ShortEntryPrice), decimalToNullable(p.ShortFilledQty), decimalToNullable(p.ShortFilledBaseQty),
		decimalToNullable(p.ShortEntryCost), decimalToNullable(p.ShortEntryFees),
		decimalToNullable(p.LongExitPrice), decimalToNullable(p.LongCloseFees),
		decimalToNullable(p.ShortExitPrice), decimalToNullable(p.ShortCloseFees),
		decimalToNullable(p.LongMarkPrice), decimalToNullable(p.ShortMarkPrice),
		decimalToNullable(p.LongUnrealizedPnL), decimalToNullable(p.ShortUnrealizedPnL),
		decimalToNullable(p.TotalFundingPnL),
		decimalToNullable(p.LongLiquidationPrice), decimalToNullable(p.ShortLiquidationPrice),
		decimalToNullable(p.LongLeverage), decimalToNullable(p.ShortLeverage),
		nullableString(p.LongMarginMode), nullableString(p.ShortMarginMode),
		decimalToNullable(p.LongNotional), decimalToNullable(p.ShortNotional),
		decimalToNullable(p.LongInitialMargin), decimalToNullable(p.LongMaintenanceMargin),
		decimalToNullable(p.LongMarginRatio), decimalToNullable(p.LongCollateral),
		decimalToNullable(p.ShortInitialMargin), decimalToNullable(p.ShortMaintenanceMargin),
		decimalToNullable(p.ShortMarginRatio), decimalToNullable(p.ShortCollateral),
		nullableString(string(p.CloseReason)),
		nullableString(p.ErrorMessage),
		p.OpenedAt, p.ClosedAt,
		p.StepsCompleted, nullableString(string(p.StopReason)),
		nullableInt(p.LongAdlQuantile), nullableInt(p.ShortAdlQuantile),
		p.LongExitImpactPct, p.ShortExitImpactPct,
		p.LongMarginReadAt, p.ShortMarginReadAt,
		// The clock of the process that writes, as the position reads it is
		// compared with are stamped by (reactor.go).
		time.Now().UTC(),
	}
}

// UpdatePosition updates a position's mutable fields, and records events of its
// deal in the same statement. Without events the statement is the update alone.
func (s *Store) UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error {
	return writePosition(ctx, s.pool, p, events)
}

// ChangePosition writes what change made of a position that it reads under a
// row lock (issue #362).
func (s *Store) ChangePosition(ctx context.Context, userID, id string, change store.PositionChange) (*domain.Position, error) {
	fail := func(err error) (*domain.Position, error) { return nil, fmt.Errorf("postgres change position: %w", err) }
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanPosition(tx.QueryRow(ctx,
		`SELECT `+positionColumns+` FROM positions WHERE user_id = $1 AND id = $2 FOR UPDATE`, userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return fail(err)
	}
	events, err := change(p)
	if errors.Is(err, store.ErrNoChange) {
		return p, err
	}
	if err != nil {
		return fail(err)
	}
	if err := writePosition(ctx, tx, p, events); err != nil {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return p, nil
}

// keepClosing locks the row of p and keeps it closing when it is stored so and p
// holds it as held: a close was asked for since p was read, and it stands.
func keepClosing(ctx context.Context, tx pgx.Tx, userID string, p *domain.Position) error {
	var status domain.PositionStatus
	var reason domain.CloseReason
	err := tx.QueryRow(ctx, `SELECT status, COALESCE(close_reason, '') FROM positions
		WHERE user_id = $1 AND id = $2 FOR UPDATE`, userID, p.ID).Scan(&status, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock the position: %w", err)
	}
	if status == domain.PositionStatusClosing &&
		(p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen) {
		p.Status, p.CloseReason = status, reason
	}
	return nil
}

// ApplyFills writes a position with the fills it did not have yet and marks
// their orders applied, in one transaction, so that a fill is added to a
// position once (issue #362). With p nil it only marks the orders.
func (s *Store) ApplyFills(ctx context.Context, userID string, p *domain.Position, orderIDs []string,
	events ...domain.DealEvent) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres apply fills: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if p != nil {
		if err := keepClosing(ctx, tx, userID, p); err != nil {
			return fmt.Errorf("postgres apply fills: %w", err)
		}
		if err := writePosition(ctx, tx, p, events); err != nil {
			return err
		}
	}
	if len(orderIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE orders SET unapplied = FALSE, updated_at = NOW()
			WHERE user_id = $1 AND id = ANY($2::uuid[])`, userID, orderIDs); err != nil {
			return fmt.Errorf("postgres apply fills: mark orders: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres apply fills: commit: %w", err)
	}
	return nil
}

func writePosition(ctx context.Context, db execer, p *domain.Position, events []domain.DealEvent) error {
	sql, args := updatePositionSQL, updatePositionArgs(p)
	if len(events) > 0 {
		encoded, err := encodeEvents(events)
		if err != nil {
			return fmt.Errorf("postgres update position: %w", err)
		}
		sql, args = updateWithEventsSQL, append(args, string(domain.DealStateOf(p.Status)), encoded)
	}
	if _, err := db.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("postgres update position: %w", err)
	}
	return nil
}

// DeletePosition removes a position and its related orders and funding payments.
// Its deal is cancelled in the same transaction, with the events given, and
// stays: deal_events.position_id goes NULL.
func (s *Store) DeletePosition(ctx context.Context, userID, id string, events ...domain.DealEvent) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres delete position begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		UPDATE deals SET state = 'cancelled', ended_at = NOW(), end_reason = 'cancelled'
		WHERE id = (SELECT deal_id FROM positions WHERE user_id = $1 AND id = $2)`, userID, id); err != nil {
		return fmt.Errorf("postgres delete position cancel deal: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE work_orders SET state = 'ended', end_reason = 'cancelled', ended_at = NOW(), updated_at = NOW()
		WHERE user_id = $1 AND position_id = $2 AND state <> 'ended'`, userID, id); err != nil {
		return fmt.Errorf("postgres delete position end work order: %w", err)
	}
	if len(events) > 0 {
		if err := appendDealEvents(ctx, tx, events); err != nil {
			return fmt.Errorf("postgres delete position: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM funding_payments WHERE user_id = $1 AND position_id = $2`, userID, id); err != nil {
		return fmt.Errorf("postgres delete position funding payments: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM orders WHERE user_id = $1 AND position_id = $2`, userID, id); err != nil {
		return fmt.Errorf("postgres delete position orders: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM positions WHERE user_id = $1 AND id = $2`, userID, id); err != nil {
		return fmt.Errorf("postgres delete position: %w", err)
	}

	return tx.Commit(ctx)
}

// decimalToNullable returns nil for zero decimals so they're stored as NULL.
func decimalToNullable(d decimal.Decimal) interface{} {
	if d.IsZero() {
		return nil
	}
	return d
}

// nullableString returns nil for empty strings.
func nullableString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// nullableInt64 returns nil for zero int64 values.
func nullableInt64(v int64) interface{} {
	if v == 0 {
		return nil
	}
	return v
}

// nullableInt returns nil for zero int values.
func nullableInt(v int) interface{} {
	if v == 0 {
		return nil
	}
	return v
}

// RecordLiquidation records that the venue forced contracts off legs of a
// position (issue #221). The position's row is locked first, so that it and an
// update of the same position cannot cross: whichever is second sees the other.
func (s *Store) RecordLiquidation(
	ctx context.Context,
	userID, positionID string,
	legs []domain.LegLiquidation,
	events ...domain.DealEvent,
) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres record liquidation: %w", err) }
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var dealID *string
	var have []domain.LegLiquidation
	err = tx.QueryRow(ctx,
		`SELECT deal_id, liquidations FROM positions WHERE user_id = $1 AND id = $2 FOR UPDATE`,
		userID, positionID).Scan(&dealID, &have)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return fail(err)
	}

	var added int64
	if dealID != nil && len(events) > 0 {
		encoded, err := encodeEvents(events)
		if err != nil {
			return fail(err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload)
			SELECT $1, $2, $3, `+eventFields+`
			FROM jsonb_array_elements($4::jsonb) WITH ORDINALITY AS a(e, n)
			WHERE NOT EXISTS (
				SELECT 1 FROM deal_events d
				WHERE d.deal_id = $1 AND d.kind = a.e->>'kind'
					AND d.payload->>'leg' = a.e->'payload'->>'leg'
					AND d.payload->>'venue_order_id' = a.e->'payload'->>'venue_order_id')
			ORDER BY a.n`, *dealID, userID, positionID, encoded)
		if err != nil {
			return fail(fmt.Errorf("insert deal events: %w", err))
		}
		added = tag.RowsAffected()
	}

	merged := domain.MergeLiquidations(have, legs)
	encoded, err := json.Marshal(merged)
	if err != nil {
		return fail(fmt.Errorf("encode the legs: %w", err))
	}
	tag, err := tx.Exec(ctx, `
		UPDATE positions SET liquidations = $3::jsonb, updated_at = NOW()
		WHERE user_id = $1 AND id = $2 AND liquidations IS DISTINCT FROM $3::jsonb`,
		userID, positionID, string(encoded))
	if err != nil {
		return fail(err)
	}
	// A position that closed before this was known. The event of its close stays
	// as it was written: the timeline is added to, not rewritten.
	if domain.LiquidatedWhole(merged) {
		if _, err := tx.Exec(ctx, `
			WITH p AS (
				UPDATE positions SET close_reason = $3
				WHERE user_id = $1 AND id = $2 AND status = 'closed'
				RETURNING deal_id
			)
			UPDATE deals SET end_reason = $3 WHERE id = (SELECT deal_id FROM p) AND state = 'closed'`,
			userID, positionID, string(domain.CloseReasonLiquidated)); err != nil {
			return fail(fmt.Errorf("set the close reason: %w", err))
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return added > 0 || tag.RowsAffected() > 0, nil
}
