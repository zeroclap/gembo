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
	DealID     string               `json:"deal_id,omitempty"` // read only for a deal with no position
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
			DealID: e.DealID, UserID: e.UserID, PositionID: e.PositionID, At: e.At, Kind: e.Kind,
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

// CancelDeal ends a deal that has not entered (issue #214). The condition is in
// the update itself, so that a cancel and an entry of the same deal cannot both
// happen: whichever takes the row first leaves the other nothing to change.
func (s *Store) CancelDeal(ctx context.Context, userID, id string, cancelled domain.DealEvent) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres cancel deal: %w", err) }
	actor, err := json.Marshal(cancelled.Actor)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}
	payload := cancelled.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	tag, err := s.pool.Exec(ctx, `
		WITH d AS (
			UPDATE deals SET state = $3, ended_at = $4::timestamptz, end_reason = $3
			WHERE id = $1 AND user_id = $2 AND state IN ($5, $6)
			RETURNING id, user_id
		), w AS (
			UPDATE work_orders SET state = 'ended', end_reason = 'cancelled', entry_end_reason = 'cancelled',
				ended_at = $4::timestamptz, updated_at = NOW()
			WHERE deal_id = (SELECT id FROM d) AND state <> 'ended'
		)
		INSERT INTO deal_events (deal_id, user_id, at, kind, actor, v, payload)
		SELECT d.id, d.user_id, $4::timestamptz, $7::text, $8::jsonb, $9::smallint, $10::jsonb FROM d`,
		id, userID, domain.DealStateCancelled, cancelled.At, domain.DealStateProposed, domain.DealStateArmed,
		cancelled.Kind, string(actor), cancelled.V, string(payload))
	if err != nil {
		return fail(err)
	}
	return tag.RowsAffected() == 1, nil
}

// CreateRefusedDeal stores a deal that was refused, with its not_sent event and
// no position (issue #215). The count of the day and the insert are under an
// advisory lock of the user, so that two refusals at once cannot pass the cap;
// the unique index on the key stores one of each refusal.
func (s *Store) CreateRefusedDeal(ctx context.Context, d *domain.Deal, refused domain.DealEvent, key string, perDay int) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres create refused deal: %w", err) }
	cols, err := encodeDeal(d)
	if err != nil {
		return fail(err)
	}
	actor, err := json.Marshal(refused.Actor)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}
	payload := refused.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	at := refused.At.UTC().Truncate(time.Microsecond) // as the database keeps it
	day := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A statement after the lock sees what the holder before it committed.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('refused_deals:' || $1::text, 0))`, d.UserID); err != nil {
		return fail(fmt.Errorf("lock the user's refused deals: %w", err))
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO deals (user_id, opportunity_key, strategy, origin, state,
			offer_at_create, offer_shown, offer_drift, request, bounds, created_by,
			created_at, ended_at, end_reason, refusal_key)
		SELECT $1::uuid, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8::jsonb, $9::jsonb, $10::jsonb, $11::jsonb,
			$12::timestamptz, $12::timestamptz, $13, $14
		WHERE (SELECT COUNT(*) FROM deals WHERE user_id = $1::uuid AND refusal_key IS NOT NULL
			AND created_at >= $15 AND created_at < $16) < $17
		ON CONFLICT (user_id, refusal_key) WHERE refusal_key IS NOT NULL DO NOTHING
		RETURNING id`,
		d.UserID, d.OpportunityKey, d.Strategy, d.Origin, domain.DealStateFailed,
		cols.offer, cols.shown, cols.drift, cols.request, cols.bounds, cols.actor,
		at, domain.DealEndRefused, key, day, day.AddDate(0, 0, 1), perDay,
	).Scan(&d.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return fail(fmt.Errorf("insert the deal: %w", err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO deal_events (deal_id, user_id, at, kind, actor, v, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		d.ID, d.UserID, at, refused.Kind, string(actor), refused.V, string(payload)); err != nil {
		return fail(fmt.Errorf("insert the deal event: %w", err))
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	d.State, d.CreatedAt, d.EndedAt, d.EndReason = domain.DealStateFailed, at, &at, domain.DealEndRefused
	return true, nil
}

// dealColumns are the JSON columns of a deal as an insert takes them.
type dealColumns struct {
	offer, shown, drift, request, bounds, actor any
}

func encodeDeal(d *domain.Deal) (dealColumns, error) {
	var c dealColumns
	offer, err := json.Marshal(d.OfferAtCreate)
	if err != nil {
		return c, fmt.Errorf("encode the offer: %w", err)
	}
	actor, err := json.Marshal(d.CreatedBy)
	if err != nil {
		return c, fmt.Errorf("encode the actor: %w", err)
	}
	if c.shown, err = nullableMarshal(d.OfferShown); err != nil {
		return c, fmt.Errorf("encode the offer shown: %w", err)
	}
	if c.drift, err = nullableMarshal(d.OfferDrift); err != nil {
		return c, fmt.Errorf("encode the offer drift: %w", err)
	}
	request := d.Request
	if len(request) == 0 {
		request = json.RawMessage(`{}`)
	}
	c.offer, c.actor, c.request, c.bounds = string(offer), string(actor), string(request), nullableJSON(d.Bounds)
	return c, nil
}

// CreatePositionWithDeal stores a position, its deal and the event of the
// acceptance in one transaction.
func (s *Store) CreatePositionWithDeal(ctx context.Context, d *domain.Deal, p *domain.Position, created domain.DealEvent) error {
	fail := func(err error) error { return fmt.Errorf("postgres create position with deal: %w", err) }
	cols, err := encodeDeal(d)
	if err != nil {
		return fail(err)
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
		cols.offer, cols.shown, cols.drift, cols.request, cols.bounds, cols.actor,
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
