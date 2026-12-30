package postgres

// Work orders (issue #362): the entry and exit of a deal by rules. Every change
// is made under a lock of the row, and whatever closes the position ends the
// order in the statement that changes it (updateWithEventsSQL).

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

const workOrderColumns = `
	id, user_id, deal_id, COALESCE(position_id::text, ''), phase, state, entry_terms, exit_terms,
	chunks, progress, baseline, hold_reason, hold_detail, entry_end_reason, end_reason,
	created_by, created_at, updated_at, ended_at,
	(SELECT strategy FROM deals WHERE deals.id = work_orders.deal_id),
	(SELECT request FROM deals WHERE deals.id = work_orders.deal_id)`

func scanWorkOrder(row pgx.Row) (domain.WorkOrder, error) {
	var (
		w                                         domain.WorkOrder
		entry, exit, progress, baseline, actorRaw []byte
	)
	if err := row.Scan(&w.ID, &w.UserID, &w.DealID, &w.PositionID, &w.Phase, &w.State, &entry, &exit,
		&w.Chunks, &progress, &baseline, &w.HoldReason, &w.HoldDetail, &w.EntryEndReason, &w.EndReason,
		&actorRaw, &w.CreatedAt, &w.UpdatedAt, &w.EndedAt, &w.Strategy, &w.Request); err != nil {
		return w, err
	}
	var pair domain.DealRequest
	if err := json.Unmarshal(w.Request, &pair); err != nil {
		return w, fmt.Errorf("decode the request of work order %s: %w", w.ID, err)
	}
	w.Symbol, w.LongExchangeID, w.ShortExchangeID = pair.Symbol, pair.LongExchangeID, pair.ShortExchangeID
	for _, field := range []struct {
		name string
		raw  []byte
		into any
	}{
		{"entry terms", entry, &w.Entry}, {"exit terms", exit, &w.Exit}, {"progress", progress, &w.Progress},
		{"baseline", baseline, &w.Baseline}, {"actor", actorRaw, &w.CreatedBy},
	} {
		if field.raw == nil {
			continue
		}
		if err := json.Unmarshal(field.raw, field.into); err != nil {
			return w, fmt.Errorf("decode the %s of work order %s: %w", field.name, w.ID, err)
		}
	}
	return w, nil
}

func listWorkOrders(ctx context.Context, q querier, clause string, args ...any) ([]domain.WorkOrder, error) {
	rows, err := q.Query(ctx, `SELECT `+workOrderColumns+` FROM work_orders `+clause, args...)
	if err != nil {
		return nil, fmt.Errorf("list work orders: %w", err)
	}
	defer rows.Close()
	out := []domain.WorkOrder{}
	for rows.Next() {
		w, err := scanWorkOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("scan work order: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list work orders: %w", err)
	}
	return out, nil
}

// workOrderJSON is the JSON columns of a work order as a statement takes them.
func workOrderJSON(w *domain.WorkOrder) (entry, exit any, progress, baseline string, err error) {
	if entry, err = nullableMarshal(w.Entry); err != nil {
		return
	}
	if exit, err = nullableMarshal(w.Exit); err != nil {
		return
	}
	p, err := json.Marshal(w.Progress)
	if err != nil {
		return
	}
	b, err := json.Marshal(w.Baseline)
	if err != nil {
		return
	}
	return entry, exit, string(p), string(b), nil
}

func insertWorkOrder(ctx context.Context, q pgx.Tx, w *domain.WorkOrder) error {
	entry, exit, progress, baseline, err := workOrderJSON(w)
	if err != nil {
		return fmt.Errorf("encode the work order: %w", err)
	}
	actor, err := json.Marshal(w.CreatedBy)
	if err != nil {
		return fmt.Errorf("encode the actor: %w", err)
	}
	err = q.QueryRow(ctx, `
		INSERT INTO work_orders (user_id, deal_id, position_id, phase, state, entry_terms, exit_terms,
			progress, baseline, created_by)
		VALUES ($1, $2, $3::uuid, $4, $5, $6::jsonb, $7::jsonb, $8::jsonb, $9::jsonb, $10::jsonb)
		RETURNING id, created_at, updated_at`,
		w.UserID, w.DealID, nullableString(w.PositionID), w.Phase, w.State, entry, exit, progress, baseline, string(actor),
	).Scan(&w.ID, &w.CreatedAt, &w.UpdatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return store.ErrWorkOrderExists
	}
	if err != nil {
		return fmt.Errorf("insert work order: %w", err)
	}
	return nil
}

// insertWorkEvents writes events on the deal of w.
func insertWorkEvents(ctx context.Context, q execer, w *domain.WorkOrder, events []domain.DealEvent) error {
	for _, e := range events {
		actor, err := json.Marshal(e.Actor)
		if err != nil {
			return fmt.Errorf("encode the actor: %w", err)
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload)
			VALUES ($1, $2, $3::uuid, $4, $5, $6, $7, $8)`,
			w.DealID, w.UserID, nullableString(w.PositionID), e.At, e.Kind, string(actor), e.V, payloadOf(e)); err != nil {
			return fmt.Errorf("insert the deal event: %w", err)
		}
	}
	return nil
}

// CreateArmedWorkDeal stores an armed deal with its work order.
func (s *Store) CreateArmedWorkDeal(ctx context.Context, d *domain.Deal, w *domain.WorkOrder, armed domain.DealEvent, most int) (bool, error) {
	return s.createArmedDeal(ctx, d, w, armed, most)
}

// EnterWorkOrder enters an armed deal and claims its order's first chunk.
func (s *Store) EnterWorkOrder(ctx context.Context, d *domain.Deal, p *domain.Position, workOrderID string,
	triggered domain.DealEvent) (bool, error) {
	return s.enterArmedDeal(ctx, d, p, workOrderID, triggered)
}

// CreateWorkOrder stores the exit order of a held position.
func (s *Store) CreateWorkOrder(ctx context.Context, w *domain.WorkOrder, events ...domain.DealEvent) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres create work order: %w", err) }
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Locked, so that the position cannot close between the check and the insert.
	err = tx.QueryRow(ctx, `
		SELECT deal_id::text FROM positions
		WHERE id = $1 AND user_id = $2 AND status IN ($3, $4) AND deal_id IS NOT NULL
		FOR UPDATE`, w.PositionID, w.UserID, domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen).Scan(&w.DealID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return fail(fmt.Errorf("read the position: %w", err))
	}
	if err := insertWorkOrder(ctx, tx, w); err != nil {
		return fail(err)
	}
	if err := insertWorkEvents(ctx, tx, w, events); err != nil {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return true, nil
}

// GetWorkOrder returns the user's work order with this id, or nil.
func (s *Store) GetWorkOrder(ctx context.Context, userID, id string) (*domain.WorkOrder, error) {
	orders, err := listWorkOrders(ctx, s.pool, `WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return nil, fmt.Errorf("postgres get work order: %w", err)
	}
	if len(orders) == 0 {
		return nil, nil
	}
	return &orders[0], nil
}

// ListWorkOrders returns the user's work orders, newest first.
func (s *Store) ListWorkOrders(ctx context.Context, userID string, all bool) ([]domain.WorkOrder, error) {
	clause := `WHERE user_id = $1`
	if !all {
		clause += ` AND state <> 'ended'`
	}
	orders, err := listWorkOrders(ctx, s.pool, clause+` ORDER BY created_at DESC, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("postgres list work orders: %w", err)
	}
	return orders, nil
}

// ListActiveWorkOrders returns every user's work orders that have not ended.
func (s *Store) ListActiveWorkOrders(ctx context.Context) ([]domain.WorkOrder, error) {
	orders, err := listWorkOrders(ctx, s.pool, `WHERE state <> 'ended' ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("postgres list active work orders: %w", err)
	}
	return orders, nil
}

// ChangeWorkOrder changes one work order under its row lock.
func (s *Store) ChangeWorkOrder(ctx context.Context, id string, change store.WorkOrderChange) (*domain.WorkOrder, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("postgres change work order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	w, err := changeWorkOrder(ctx, tx, id, change)
	if err != nil || w == nil {
		return w, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("postgres change work order: %w", err)
	}
	return w, nil
}

// ApplyWorkFills writes a chunk's fills and what they make of its order in one
// transaction. The position is written first: a change of its status may end
// the order, and change sees it so.
func (s *Store) ApplyWorkFills(ctx context.Context, userID string, p *domain.Position, orderIDs []string,
	workOrderID string, change store.WorkOrderChange, events ...domain.DealEvent) (*domain.WorkOrder, error) {
	fail := func(err error) (*domain.WorkOrder, error) {
		return nil, fmt.Errorf("postgres apply work fills: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if p != nil {
		if err := keepClosing(ctx, tx, userID, p); err != nil {
			return fail(err)
		}
		if err := writePosition(ctx, tx, p, events); err != nil {
			return fail(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET unapplied = FALSE WHERE user_id = $1 AND id = ANY($2::uuid[])`,
		userID, orderIDs); err != nil {
		return fail(fmt.Errorf("mark the orders applied: %w", err))
	}
	w, err := changeWorkOrder(ctx, tx, workOrderID, change)
	if err != nil && !errors.Is(err, store.ErrNoChange) {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return w, nil
}

// changeWorkOrder reads the order for update, applies change and writes it.
func changeWorkOrder(ctx context.Context, tx pgx.Tx, id string, change store.WorkOrderChange) (*domain.WorkOrder, error) {
	w, err := scanWorkOrder(tx.QueryRow(ctx, `SELECT `+workOrderColumns+` FROM work_orders WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres read work order: %w", err)
	}
	before := w
	events, err := change(&w)
	if errors.Is(err, store.ErrNoChange) {
		return &before, store.ErrNoChange
	}
	if err != nil {
		return nil, err
	}
	entry, exit, progress, baseline, err := workOrderJSON(&w)
	if err != nil {
		return nil, fmt.Errorf("encode the work order: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		UPDATE work_orders SET phase = $2, state = $3, entry_terms = $4::jsonb, exit_terms = $5::jsonb, chunks = $6,
			progress = $7::jsonb, baseline = $8::jsonb, hold_reason = $9, hold_detail = $10,
			entry_end_reason = $11, end_reason = $12, updated_at = NOW(),
			ended_at = CASE WHEN $3 = 'ended' THEN COALESCE(ended_at, NOW()) END
		WHERE id = $1
		RETURNING updated_at, ended_at`,
		w.ID, w.Phase, w.State, entry, exit, w.Chunks, progress, baseline, w.HoldReason, w.HoldDetail,
		w.EntryEndReason, w.EndReason).Scan(&w.UpdatedAt, &w.EndedAt); err != nil {
		return nil, fmt.Errorf("postgres write work order: %w", err)
	}
	if err := insertWorkEvents(ctx, tx, &w, events); err != nil {
		return nil, fmt.Errorf("postgres write work order: %w", err)
	}
	return &w, nil
}

var _ store.WorkOrderStore = (*Store)(nil)
