package postgres

// Armed deals (issue #216): deals that wait, with no position, for
// position-manager to find their conditions met. Every change of one is
// conditional on it still being armed, in the statement or the transaction that
// makes the change, so that a cancel, an expiry and an entry of the same deal
// cannot more than one happen, and a deal enters at most once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
)

// CreateArmedDeal stores d, which has no position, as armed until d.ExpiresAt,
// with the event of the acceptance. It stores nothing, and reports false, when
// the user already has most armed deals whose time has not run out. The count and the insert are under an
// advisory lock of the user, so that two arms at once cannot pass it.
func (s *Store) CreateArmedDeal(ctx context.Context, d *domain.Deal, armed domain.DealEvent, most int) (bool, error) {
	return s.createArmedDeal(ctx, d, nil, armed, most)
}

// createArmedDeal is CreateArmedDeal, with the deal's work order when it has one.
func (s *Store) createArmedDeal(ctx context.Context, d *domain.Deal, w *domain.WorkOrder, armed domain.DealEvent, most int) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres create armed deal: %w", err) }
	cols, err := encodeDeal(d)
	if err != nil {
		return fail(err)
	}
	actor, err := json.Marshal(armed.Actor)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('armed_deals:' || $1::text, 0))`, d.UserID); err != nil {
		return fail(fmt.Errorf("lock the user's armed deals: %w", err))
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO deals (user_id, opportunity_key, strategy, origin, state,
			offer_at_create, offer_shown, offer_drift, request, bounds, created_by, expires_at)
		SELECT $1::uuid, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8::jsonb, $9::jsonb, $10::jsonb, $11::jsonb,
			$12::timestamptz
		-- One whose time ran out and that position-manager has not ended yet does
		-- not count.
		WHERE (SELECT COUNT(*) FROM deals WHERE user_id = $1::uuid AND state = $5 AND expires_at > NOW()) < $13
		RETURNING id, created_at`,
		d.UserID, d.OpportunityKey, d.Strategy, d.Origin, domain.DealStateArmed,
		cols.offer, cols.shown, cols.drift, cols.request, cols.bounds, cols.actor, d.ExpiresAt, most,
	).Scan(&d.ID, &d.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return fail(fmt.Errorf("insert the deal: %w", err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO deal_events (deal_id, user_id, at, kind, actor, v, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		d.ID, d.UserID, armed.At, armed.Kind, string(actor), armed.V, payloadOf(armed)); err != nil {
		return fail(fmt.Errorf("insert the deal event: %w", err))
	}
	if w != nil {
		w.DealID, w.UserID = d.ID, d.UserID
		if err := insertWorkOrder(ctx, tx, w); err != nil {
			return fail(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	d.State = domain.DealStateArmed
	return true, nil
}

// ListArmedDeals returns every user's armed deals, the one that expires first
// first, so that position-manager can evaluate them.
func (s *Store) ListArmedDeals(ctx context.Context) ([]domain.Deal, error) {
	rows, err := s.pool.Query(ctx, dealSelect+` WHERE d.state = 'armed'
		AND NOT EXISTS (SELECT 1 FROM work_orders w WHERE w.deal_id = d.id) ORDER BY d.expires_at, d.id`)
	if err != nil {
		return nil, fmt.Errorf("postgres list armed deals: %w", err)
	}
	defer rows.Close()
	deals := []domain.Deal{}
	for rows.Next() {
		d, err := scanDeal(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres scan armed deal: %w", err)
		}
		deals = append(deals, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list armed deals: %w", err)
	}
	return deals, nil
}

// ExpireDeal ends the user's armed deal with this id as expired, with the event,
// when its time has run out at expired.At. It reports false, and writes nothing,
// when there is no such deal.
func (s *Store) ExpireDeal(ctx context.Context, userID, id string, expired domain.DealEvent) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres expire deal: %w", err) }
	actor, err := json.Marshal(expired.Actor)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}
	tag, err := s.pool.Exec(ctx, `
		WITH d AS (
			UPDATE deals SET state = $3, ended_at = $4::timestamptz, end_reason = $3
			WHERE id = $1 AND user_id = $2 AND state = $5 AND expires_at <= $4::timestamptz
			RETURNING id, user_id
		), w AS (
			UPDATE work_orders SET state = 'ended', end_reason = 'expired', entry_end_reason = 'expired',
				ended_at = $4::timestamptz, updated_at = NOW()
			WHERE deal_id = (SELECT id FROM d) AND state <> 'ended'
		)
		INSERT INTO deal_events (deal_id, user_id, at, kind, actor, v, payload)
		SELECT d.id, d.user_id, $4::timestamptz, $6::text, $7::jsonb, $8::smallint, $9::jsonb FROM d`,
		id, userID, domain.DealStateExpired, expired.At, domain.DealStateArmed,
		expired.Kind, string(actor), expired.V, payloadOf(expired))
	if err != nil {
		return fail(err)
	}
	return tag.RowsAffected() == 1, nil
}

// EnterArmedDeal claims the armed deal d and stores its position with it, in one
// transaction: the deal becomes entering, keeps d.OfferAtCreate as the offer it
// acted on, and gets the triggered event. It reports false, and writes nothing,
// when the deal is no longer armed or its time has run out at triggered.At, so
// that a deal enters at most once. It sets p's id and times.
func (s *Store) EnterArmedDeal(ctx context.Context, d *domain.Deal, p *domain.Position, triggered domain.DealEvent) (bool, error) {
	return s.enterArmedDeal(ctx, d, p, "", triggered)
}

// enterArmedDeal is EnterArmedDeal. With a work order, it also claims the first
// chunk of that order, and reports false when the order is no longer waiting to
// enter.
func (s *Store) enterArmedDeal(ctx context.Context, d *domain.Deal, p *domain.Position, workOrderID string,
	triggered domain.DealEvent) (bool, error) {
	fail := func(err error) (bool, error) { return false, fmt.Errorf("postgres enter armed deal: %w", err) }
	offer, err := json.Marshal(d.OfferAtCreate)
	if err != nil {
		return fail(fmt.Errorf("encode the offer: %w", err))
	}
	actor, err := json.Marshal(triggered.Actor)
	if err != nil {
		return fail(fmt.Errorf("encode the actor: %w", err))
	}
	state := domain.DealStateOf(p.Status)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The row is locked from here to the commit: a cancel or another entry of
	// this deal waits, and then finds it no longer armed.
	tag, err := tx.Exec(ctx, `
		UPDATE deals SET state = $3, offer_at_create = $4::jsonb
		WHERE id = $1 AND user_id = $2 AND state = $5 AND expires_at > $6::timestamptz`,
		d.ID, d.UserID, state, string(offer), domain.DealStateArmed, triggered.At)
	if err != nil {
		return fail(fmt.Errorf("claim the deal: %w", err))
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	p.DealID = d.ID
	if err := insertPosition(ctx, tx, p); err != nil {
		return fail(err)
	}
	if workOrderID != "" {
		tag, err := tx.Exec(ctx, `
			UPDATE work_orders SET state = 'sending', chunks = chunks + 1, position_id = $3,
				hold_reason = '', hold_detail = '', updated_at = NOW()
			WHERE id = $1 AND deal_id = $2 AND state = 'waiting' AND phase = 'entry'`, workOrderID, d.ID, p.ID)
		if err != nil {
			return fail(fmt.Errorf("claim the work order: %w", err))
		}
		if tag.RowsAffected() != 1 {
			return false, nil
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb || jsonb_build_object('position_id', $3::uuid))`,
		d.ID, d.UserID, p.ID, triggered.At, triggered.Kind, string(actor), triggered.V, payloadOf(triggered)); err != nil {
		return fail(fmt.Errorf("insert the deal event: %w", err))
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	d.State, d.PositionID = state, p.ID
	return true, nil
}

// AppendEventsOfDeals records events of deals that have no position, each named
// by its DealID and UserID. An event of a deal that is not there is not stored.
func (s *Store) AppendEventsOfDeals(ctx context.Context, events ...domain.DealEvent) error {
	if len(events) == 0 {
		return nil
	}
	encoded, err := encodeEvents(events)
	if err != nil {
		return fmt.Errorf("postgres append events of deals: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO deal_events (deal_id, user_id, at, kind, actor, v, payload)
		SELECT d.id, d.user_id, `+eventFields+`
		FROM jsonb_array_elements($1::jsonb) WITH ORDINALITY AS a(e, n)
		JOIN deals d ON d.id = (a.e->>'deal_id')::uuid AND d.user_id = (a.e->>'user_id')::uuid
		ORDER BY a.n`, encoded); err != nil {
		return fmt.Errorf("postgres append events of deals: %w", err)
	}
	return nil
}

// ListUnsentArmedPositions returns the positions of armed deals that are still
// pending: position-manager made them and stopped before it sent anything.
func (s *Store) ListUnsentArmedPositions(ctx context.Context) ([]domain.Position, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+positionColumns+` FROM positions
		WHERE status = $1 AND deal_id IN (SELECT id FROM deals WHERE expires_at IS NOT NULL)
		ORDER BY created_at`, domain.PositionStatusPending)
	if err != nil {
		return nil, fmt.Errorf("postgres list unsent armed positions: %w", err)
	}
	defer rows.Close()
	positions := []domain.Position{}
	for rows.Next() {
		p, err := scanPosition(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres scan unsent armed position: %w", err)
		}
		positions = append(positions, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list unsent armed positions: %w", err)
	}
	return positions, nil
}

// payloadOf is an event's payload as a statement takes it.
func payloadOf(e domain.DealEvent) string {
	if len(e.Payload) == 0 {
		return `{}`
	}
	return string(e.Payload)
}
