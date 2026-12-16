package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeroclap/gembo/internal/domain"
)

// eventRow is one element of the JSON array the event statements read.
type eventRow struct {
	UserID     string               `json:"user_id"`
	PositionID string               `json:"position_id"`
	At         time.Time            `json:"at"`
	Kind       domain.DealEventKind `json:"kind"`
	Actor      domain.Actor         `json:"actor"`
	V          int                  `json:"v"`
	Payload    json.RawMessage      `json:"payload"`
}

// eventFields reads the columns from at to payload of an element, which the
// statement names a.e.
const eventFields = `(a.e->>'at')::timestamptz, a.e->>'kind', a.e->'actor', (a.e->>'v')::smallint, a.e->'payload'`

// encodeEvents is the events of one write as the statements read them. They are
// listed by their time, so one that is stamped before the event given ahead of
// it takes that time: events written together keep the writer's order.
func encodeEvents(events []domain.DealEvent) (string, error) {
	rows := make([]eventRow, len(events))
	var last time.Time
	for i, e := range events {
		if e.At.Before(last) {
			e.At = last
		}
		last = e.At
		rows[i] = eventRow{
			UserID: e.UserID, PositionID: e.PositionID, At: e.At, Kind: e.Kind,
			Actor: e.Actor, V: e.V, Payload: e.Payload,
		}
		if len(e.Payload) == 0 {
			rows[i].Payload = json.RawMessage(`{}`)
		}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return "", fmt.Errorf("encode deal events: %w", err)
	}
	return string(b), nil
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// appendDealEvents inserts events on the deals of the positions they name, each
// of its own user. An event of a position that is not there is not stored.
func appendDealEvents(ctx context.Context, q execer, events []domain.DealEvent) error {
	encoded, err := encodeEvents(events)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload)
		SELECT p.deal_id, p.user_id, p.id, `+eventFields+`
		FROM jsonb_array_elements($1::jsonb) WITH ORDINALITY AS a(e, n)
		JOIN positions p ON p.id = (a.e->>'position_id')::uuid AND p.user_id = (a.e->>'user_id')::uuid
		WHERE p.deal_id IS NOT NULL
		ORDER BY a.n`, encoded)
	if err != nil {
		return fmt.Errorf("insert deal events: %w", err)
	}
	return nil
}

// AppendDealEvents records events that change no position column.
func (s *Store) AppendDealEvents(ctx context.Context, events ...domain.DealEvent) error {
	if len(events) == 0 {
		return nil
	}
	if err := appendDealEvents(ctx, s.pool, events); err != nil {
		return fmt.Errorf("postgres append deal events: %w", err)
	}
	return nil
}

// CreatePositionWithDeal stores a position, its deal and the event of the
// acceptance in one transaction.
func (s *Store) CreatePositionWithDeal(ctx context.Context, d *domain.Deal, p *domain.Position, created domain.DealEvent) error {
	fail := func(err error) error { return fmt.Errorf("postgres create position with deal: %w", err) }
	offer, err := json.Marshal(d.OfferAtCreate)
	if err != nil {
		return fail(fmt.Errorf("encode the offer: %w", err))
	}
	actor, err := json.Marshal(d.CreatedBy)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}
	shown, err := nullableMarshal(d.OfferShown)
	if err != nil {
		return fail(fmt.Errorf("encode the offer shown: %w", err))
	}
	drift, err := nullableMarshal(d.OfferDrift)
	if err != nil {
		return fail(fmt.Errorf("encode the offer drift: %w", err))
	}
	request := d.Request
	if len(request) == 0 {
		request = json.RawMessage(`{}`)
	}
	d.State = domain.DealStateOf(p.Status)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	err = tx.QueryRow(ctx, `
		INSERT INTO deals (user_id, opportunity_key, strategy, origin, state,
			offer_at_create, offer_shown, offer_drift, request, bounds, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, created_at`,
		p.UserID, d.OpportunityKey, d.Strategy, d.Origin, d.State,
		string(offer), shown, drift, string(request), nullableJSON(d.Bounds), string(actor),
	).Scan(&d.ID, &d.CreatedAt)
	if err != nil {
		return fail(fmt.Errorf("insert the deal: %w", err))
	}
	d.UserID, p.DealID = p.UserID, d.ID
	if err := insertPosition(ctx, tx, p); err != nil {
		return fail(err)
	}
	d.PositionID = p.ID

	created.PositionID, created.UserID = p.ID, p.UserID
	payload := created.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	createdActor, err := json.Marshal(created.Actor)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}
	// The id of the position is not known until it is inserted.
	_, err = tx.Exec(ctx, `
		INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb || jsonb_build_object('position_id', $3::uuid))`,
		d.ID, p.UserID, p.ID, created.At, created.Kind, string(createdActor), created.V, string(payload))
	if err != nil {
		return fail(fmt.Errorf("insert the deal event: %w", err))
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return nil
}

// nullableMarshal is v as JSON, or NULL for a nil pointer.
func nullableMarshal[T any](v *T) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// GetDeal returns the user's deal with this id, or the one of the position with
// it, and nil when there is none. id is a UUID.
func (s *Store) GetDeal(ctx context.Context, userID, id string) (*domain.Deal, error) {
	var (
		d                                    domain.Deal
		offer, shown, drift, request, bounds []byte
		actor                                []byte
	)
	err := s.pool.QueryRow(ctx, `
		SELECT d.id, d.user_id, d.opportunity_key, d.strategy, d.origin, d.state,
			d.offer_at_create, d.offer_shown, d.offer_drift, d.request, d.bounds, d.created_by,
			d.created_at, d.ended_at, COALESCE(d.end_reason, ''), COALESCE(p.id::text, '')
		FROM deals d
		LEFT JOIN positions p ON p.deal_id = d.id
		WHERE d.user_id = $1 AND (d.id = $2 OR p.id = $2)`, userID, id,
	).Scan(&d.ID, &d.UserID, &d.OpportunityKey, &d.Strategy, &d.Origin, &d.State,
		&offer, &shown, &drift, &request, &bounds, &actor,
		&d.CreatedAt, &d.EndedAt, &d.EndReason, &d.PositionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get deal: %w", err)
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
			return nil, fmt.Errorf("postgres get deal: decode %s: %w", f.name, err)
		}
	}
	return &d, nil
}

// ListDealEvents returns a deal's events in the order they happened.
func (s *Store) ListDealEvents(ctx context.Context, userID, dealID string) ([]domain.DealEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, deal_id, user_id, COALESCE(position_id::text, ''), at, kind, actor, v, payload, derived
		FROM deal_events
		WHERE user_id = $1 AND deal_id = $2
		ORDER BY at, id`, userID, dealID)
	if err != nil {
		return nil, fmt.Errorf("postgres list deal events: %w", err)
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
			return nil, fmt.Errorf("postgres scan deal event: %w", err)
		}
		if err := json.Unmarshal(actor, &e.Actor); err != nil {
			return nil, fmt.Errorf("postgres scan deal event: decode the actor: %w", err)
		}
		e.Payload = payload
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list deal events: %w", err)
	}
	return events, nil
}
