package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// querier is what a read runs on: the pool, or a transaction of it.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// snapshot runs read in one read-only repeatable-read transaction, so that what
// it reads was all true at one instant.
func (s *Store) snapshot(ctx context.Context, read func(q querier) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := read(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// dealSelect is what every read of deals selects, in the order scanDeal reads.
const dealSelect = `
	SELECT d.id, d.user_id, d.opportunity_key, d.strategy, d.origin, d.state,
		d.offer_at_create, d.offer_shown, d.offer_drift, d.request, d.bounds, d.created_by,
		d.created_at, d.ended_at, COALESCE(d.end_reason, ''), COALESCE(p.id::text, ''), d.expires_at
	FROM deals d
	LEFT JOIN positions p ON p.deal_id = d.id`

func scanDeal(row interface{ Scan(...any) error }) (domain.Deal, error) {
	var (
		d                                    domain.Deal
		offer, shown, drift, request, bounds []byte
		actor                                []byte
	)
	if err := row.Scan(&d.ID, &d.UserID, &d.OpportunityKey, &d.Strategy, &d.Origin, &d.State,
		&offer, &shown, &drift, &request, &bounds, &actor,
		&d.CreatedAt, &d.EndedAt, &d.EndReason, &d.PositionID, &d.ExpiresAt); err != nil {
		return domain.Deal{}, err
	}
	d.Request, d.Bounds = request, bounds
	for _, f := range []struct {
		name string
		raw  []byte
		into any
	}{
		{"offer", offer, &d.OfferAtCreate},
		{"offer shown", shown, &d.OfferShown},
		{"offer drift", drift, &d.OfferDrift},
		{"actor", actor, &d.CreatedBy},
	} {
		if len(f.raw) == 0 {
			continue
		}
		if err := json.Unmarshal(f.raw, f.into); err != nil {
			return domain.Deal{}, fmt.Errorf("decode the %s of deal %s: %w", f.name, d.ID, err)
		}
	}
	return d, nil
}

// getDeal is the user's deal with this id, or the one of the position with it,
// and nil when there is none.
func getDeal(ctx context.Context, q querier, userID, id string) (*domain.Deal, error) {
	d, err := scanDeal(q.QueryRow(ctx, dealSelect+` WHERE d.user_id = $1 AND (d.id = $2 OR p.id = $2)`, userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get deal: %w", err)
	}
	return &d, nil
}

// listEvents are the events of the user's deals with these ids, of these kinds
// or of every kind when none is named, in the order they happened.
func listEvents(ctx context.Context, q querier, userID string, dealIDs []string, kinds []domain.DealEventKind) ([]domain.DealEvent, error) {
	var named []string // NULL, for every kind
	for _, k := range kinds {
		named = append(named, string(k))
	}
	rows, err := q.Query(ctx, `
		SELECT id, deal_id, user_id, COALESCE(position_id::text, ''), at, kind, actor, v, payload, derived
		FROM deal_events
		WHERE user_id = $1 AND deal_id = ANY($2::uuid[]) AND ($3::text[] IS NULL OR kind = ANY($3))
		ORDER BY at, id`, userID, dealIDs, named)
	if err != nil {
		return nil, fmt.Errorf("list deal events: %w", err)
	}
	defer rows.Close()
	events := []domain.DealEvent{}
	for rows.Next() {
		var (
			e              domain.DealEvent
			actor, payload []byte
		)
		if err := rows.Scan(&e.ID, &e.DealID, &e.UserID, &e.PositionID, &e.At, &e.Kind,
			&actor, &e.V, &payload, &e.Derived); err != nil {
			return nil, fmt.Errorf("scan deal event: %w", err)
		}
		if err := json.Unmarshal(actor, &e.Actor); err != nil {
			return nil, fmt.Errorf("decode the actor of event %d: %w", e.ID, err)
		}
		e.Payload = payload
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list deal events: %w", err)
	}
	return events, nil
}

// fillRecords adds to each record its position, its stored P&L, as report
// selects it, and, when kinds is not nil, its events of those kinds, all of them
// when it is empty.
func fillRecords(ctx context.Context, q querier, userID string, records []domain.DealRecord, report string, kinds []domain.DealEventKind) error {
	if len(records) == 0 {
		return nil
	}
	ids := make([]string, len(records))
	byID := make(map[string]*domain.DealRecord, len(records))
	for i := range records {
		ids[i] = records[i].Deal.ID
		byID[ids[i]] = &records[i]
	}

	rows, err := q.Query(ctx, `SELECT `+positionColumns+` FROM positions WHERE user_id = $1 AND deal_id = ANY($2::uuid[])`,
		userID, ids)
	if err != nil {
		return fmt.Errorf("list positions of deals: %w", err)
	}
	defer rows.Close()
	byPosition := map[string]*domain.DealRecord{}
	for rows.Next() {
		p, err := scanPosition(rows)
		if err != nil {
			return fmt.Errorf("scan position: %w", err)
		}
		if rec := byID[p.DealID]; rec != nil {
			rec.Position = p
			byPosition[p.ID] = rec
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list positions of deals: %w", err)
	}

	positionIDs := make([]string, 0, len(byPosition))
	for id := range byPosition {
		positionIDs = append(positionIDs, id)
	}
	reports, err := q.Query(ctx,
		`SELECT position_id::text, `+report+` FROM position_pnl WHERE user_id = $1 AND position_id = ANY($2::uuid[])`,
		userID, positionIDs)
	if err != nil {
		return fmt.Errorf("list P&L of deals: %w", err)
	}
	defer reports.Close()
	for reports.Next() {
		var (
			id  string
			raw []byte
			r   domain.PositionPnL
		)
		if err := reports.Scan(&id, &raw); err != nil {
			return fmt.Errorf("scan position pnl: %w", err)
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("decode the P&L of position %s: %w", id, err)
		}
		if rec := byPosition[id]; rec != nil {
			rec.PnL = &r
		}
	}
	if err := reports.Err(); err != nil {
		return fmt.Errorf("list P&L of deals: %w", err)
	}

	orders, err := listWorkOrders(ctx, q, `WHERE user_id = $1 AND deal_id = ANY($2::uuid[]) ORDER BY created_at`,
		userID, ids)
	if err != nil {
		return err
	}
	for i := range orders {
		if rec := byID[orders[i].DealID]; rec != nil {
			rec.WorkOrders = append(rec.WorkOrders, orders[i])
		}
	}

	if kinds == nil {
		return nil
	}
	events, err := listEvents(ctx, q, userID, ids, kinds)
	if err != nil {
		return err
	}
	for _, e := range events {
		if rec := byID[e.DealID]; rec != nil {
			rec.Events = append(rec.Events, e)
		}
	}
	return nil
}

// ReadDeal returns everything stored of the user's deal with this id, or of the
// one of the position with it, and nil when there is none. id is a UUID.
func (s *Store) ReadDeal(ctx context.Context, userID, id string) (*domain.DealRecord, error) {
	var record *domain.DealRecord
	err := s.snapshot(ctx, func(q querier) error {
		d, err := getDeal(ctx, q, userID, id)
		if err != nil || d == nil {
			return err
		}
		records := []domain.DealRecord{{Deal: *d}}
		if err := fillRecords(ctx, q, userID, records, "report", []domain.DealEventKind{}); err != nil {
			return err
		}
		if p := records[0].Position; p != nil {
			rows, err := q.Query(ctx, listOrdersSQL, userID, p.ID)
			if err != nil {
				return fmt.Errorf("list orders: %w", err)
			}
			if records[0].Orders, err = scanOrders(rows); err != nil {
				return fmt.Errorf("list orders: %w", err)
			}
		}
		record = &records[0]
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres read deal: %w", err)
	}
	return record, nil
}

// ReadDeals returns the user's deals that match f, newest first. Their P&L
// comes without its entries.
func (s *Store) ReadDeals(ctx context.Context, userID string, f domain.DealFilter) ([]domain.DealRecord, error) {
	query := dealSelect + ` WHERE d.user_id = $1`
	args := []any{userID}
	where := func(condition string, arg any) {
		args = append(args, arg)
		query += fmt.Sprintf(" AND "+condition, len(args))
	}
	if len(f.States) > 0 {
		states := make([]string, len(f.States))
		for i, state := range f.States {
			states[i] = string(state)
		}
		where("d.state = ANY($%d)", states)
	}
	if f.Strategy != "" {
		where("d.strategy = $%d", string(f.Strategy))
	}
	if !f.From.IsZero() {
		where("d.created_at >= $%d", f.From)
	}
	if !f.Before.IsZero() {
		where("d.created_at < $%d", f.Before)
	}
	query += ` ORDER BY d.created_at DESC, d.id`

	var kinds []domain.DealEventKind
	if len(f.EventKinds) > 0 {
		kinds = f.EventKinds
	}
	records := []domain.DealRecord{}
	err := s.snapshot(ctx, func(q querier) error {
		rows, err := q.Query(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("list deals: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanDeal(rows)
			if err != nil {
				return fmt.Errorf("scan deal: %w", err)
			}
			records = append(records, domain.DealRecord{Deal: d})
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list deals: %w", err)
		}
		// The dated amounts of a P&L are many, and only one deal's trace counts them.
		return fillRecords(ctx, q, userID, records, "report - 'entries'", kinds)
	})
	if err != nil {
		return nil, fmt.Errorf("postgres read deals: %w", err)
	}
	return records, nil
}
