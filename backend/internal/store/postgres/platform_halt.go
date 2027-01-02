package postgres

// The halt of the whole platform and the record of each (issue #398).
// order_guard's one row is what holds orders back. Every change of a halt locks
// it first, so that two changes cannot cross, and writes the halt's record and
// what users are told in the same transaction.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/redact"
	"github.com/zeroclap/gembo/internal/store"
)

var _ store.PlatformHaltStore = (*Store)(nil)

const selectHalts = `
	SELECT h.id::text, h.kind, h.source, h.message, h.note, h.expected_back,
		h.started_at, COALESCE(s.email, ''), h.updated_at, COALESCE(u.email, ''),
		h.ended_at, COALESCE(e.email, '')
	FROM platform_halts h
	LEFT JOIN users s ON s.id = h.started_by
	LEFT JOIN users u ON u.id = h.updated_by
	LEFT JOIN users e ON e.id = h.ended_by `

func scanHalt(row pgx.Row) (domain.PlatformHalt, error) {
	var h domain.PlatformHalt
	if err := row.Scan(&h.ID, &h.Kind, &h.Source, &h.Message, &h.Note, &h.ExpectedBack,
		&h.StartedAt, &h.StartedBy, &h.UpdatedAt, &h.UpdatedBy, &h.EndedAt, &h.EndedBy); err != nil {
		return domain.PlatformHalt{}, err
	}
	h.StartedAt, h.UpdatedAt = h.StartedAt.UTC(), h.UpdatedAt.UTC()
	h.ExpectedBack, h.EndedAt = utcTime(h.ExpectedBack), utcTime(h.EndedAt)
	return h, nil
}

func utcTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// lockSwitch is the order guard's kill switch, locked until tx ends.
func lockSwitch(ctx context.Context, tx pgx.Tx) (domain.KillSwitch, error) {
	var (
		ks    domain.KillSwitch
		since *time.Time
	)
	err := tx.QueryRow(ctx, `SELECT halted, halt_reason, halted_at FROM order_guard WHERE id = 1 FOR UPDATE`).
		Scan(&ks.Halted, &ks.Reason, &since)
	if errors.Is(err, pgx.ErrNoRows) {
		return ks, errors.New("the order_guard row is missing")
	}
	if err != nil {
		return ks, err
	}
	if since != nil {
		ks.Since = since.UTC()
	}
	return ks, nil
}

// openHalt is the record of the halt that ks is. recorded is false when there
// is none, which is a halt set by a release that kept no record: what is said
// of it is then what ks says.
func openHalt(ctx context.Context, q querier, ks domain.KillSwitch) (h domain.PlatformHalt, recorded bool, err error) {
	h, err = scanHalt(q.QueryRow(ctx, selectHalts+`WHERE h.ended_at IS NULL AND h.started_at = $1`, ks.Since))
	if err == nil {
		return h, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.PlatformHalt{}, false, err
	}
	message := ks.Reason
	if message == "" {
		message = domain.HaltIncident.SuggestedMessage()
	}
	return domain.PlatformHalt{
		Kind: domain.HaltIncident, Source: domain.HaltByUnknown, Message: message,
		StartedAt: ks.Since, UpdatedAt: ks.Since,
	}, false, nil
}

// insertHalt records h and sets its ID. A record left open by a release that
// resumed without closing it is closed first: there is one open at a time.
func insertHalt(ctx context.Context, tx pgx.Tx, h *domain.PlatformHalt, byUserID string) error {
	if _, err := tx.Exec(ctx, `UPDATE platform_halts SET ended_at = now() WHERE ended_at IS NULL`); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `
		INSERT INTO platform_halts (kind, source, message, note, expected_back, started_at, started_by, updated_at, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, '')::uuid, $8, NULLIF($7, '')::uuid)
		RETURNING id::text`,
		h.Kind, h.Source, h.Message, h.Note, h.ExpectedBack, h.StartedAt, byUserID, h.UpdatedAt).Scan(&h.ID)
}

// adoptHalt is openHalt for a change: a halt with no record gets one.
func adoptHalt(ctx context.Context, tx pgx.Tx, ks domain.KillSwitch) (domain.PlatformHalt, error) {
	h, recorded, err := openHalt(ctx, tx, ks)
	if err != nil || recorded {
		return h, err
	}
	if err := insertHalt(ctx, tx, &h, ""); err != nil {
		return domain.PlatformHalt{}, err
	}
	return h, nil
}

// CurrentHalt is the halt that holds, nil while trading is on.
func (s *Store) CurrentHalt(ctx context.Context) (*domain.PlatformHalt, error) {
	var current *domain.PlatformHalt
	err := s.snapshot(ctx, func(q querier) error {
		var err error
		current, err = currentHalt(ctx, q)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("postgres read halt: %w", err)
	}
	return current, nil
}

func currentHalt(ctx context.Context, q querier) (*domain.PlatformHalt, error) {
	var (
		ks    domain.KillSwitch
		since *time.Time
	)
	err := q.QueryRow(ctx, `SELECT halted, halt_reason, halted_at FROM order_guard WHERE id = 1`).
		Scan(&ks.Halted, &ks.Reason, &since)
	if err != nil {
		return nil, err
	}
	if !ks.Halted {
		return nil, nil
	}
	if since != nil {
		ks.Since = since.UTC()
	}
	h, _, err := openHalt(ctx, q, ks)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

// StartHalt halts and tells every user. Halting again changes nothing.
//
// The halt is what must not fail: a record or a notification that cannot be
// stored is logged and left out.
func (s *Store) StartHalt(ctx context.Context, n domain.NewHalt, byUserID string) (domain.PlatformHalt, bool, error) {
	fail := func(err error) (domain.PlatformHalt, bool, error) {
		return domain.PlatformHalt{}, false, fmt.Errorf("postgres halt: %w", err)
	}
	if n.Message == "" {
		n.Message = n.Kind.SuggestedMessage()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // nothing to do after a commit

	ks, err := lockSwitch(ctx, tx)
	if err != nil {
		return fail(err)
	}
	if ks.Halted {
		h, _, err := openHalt(ctx, tx, ks)
		if err != nil {
			return fail(err)
		}
		return h, false, nil
	}
	var at time.Time
	err = tx.QueryRow(ctx,
		`UPDATE order_guard SET halted = TRUE, halted_at = now(), halt_reason = $1 WHERE id = 1 RETURNING halted_at`,
		n.Message).Scan(&at)
	if err != nil {
		return fail(err)
	}
	at = at.UTC()
	h := domain.PlatformHalt{
		Kind: n.Kind, Source: n.Source, Message: n.Message, Note: n.Note, ExpectedBack: utcTime(n.ExpectedBack),
		StartedAt: at, UpdatedAt: at,
	}
	recorded := h
	err = pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
		// A lock of the record holds the halt up no longer than this.
		if _, err := savepoint.Exec(ctx, `SET LOCAL lock_timeout = '500ms'; SET LOCAL statement_timeout = '2s'`); err != nil {
			return err
		}
		if err := insertHalt(ctx, savepoint, &recorded, byUserID); err != nil {
			return err
		}
		var err error
		recorded, _, err = openHalt(ctx, savepoint, domain.KillSwitch{Halted: true, Reason: n.Message, Since: at})
		return err
	})
	if err != nil {
		slog.Error("halt not recorded", "error", err)
	} else {
		h = recorded
	}
	announce(ctx, tx, notify.Halted(h))
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return h, true, nil
}

// ChangeHalt changes the message, the time trading is expected back and the note
// of the halt that holds, and tells every user again when asked to.
func (s *Store) ChangeHalt(ctx context.Context, c domain.HaltChange, byUserID string) (domain.PlatformHalt, error) {
	var none domain.PlatformHalt
	fail := func(err error) (domain.PlatformHalt, error) { return none, fmt.Errorf("postgres change halt: %w", err) }
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // nothing to do after a commit

	ks, err := lockSwitch(ctx, tx)
	if err != nil {
		return fail(err)
	}
	if !ks.Halted {
		return none, store.ErrNotHalted
	}
	h, err := adoptHalt(ctx, tx, ks)
	if err != nil {
		return fail(err)
	}
	if c.Message != nil {
		if h.Message = *c.Message; h.Message == "" {
			h.Message = h.Kind.SuggestedMessage()
		}
	}
	if c.Note != nil {
		h.Note = *c.Note
	}
	switch {
	case c.ClearExpectedBack:
		h.ExpectedBack = nil
	case c.ExpectedBack != nil:
		h.ExpectedBack = utcTime(c.ExpectedBack)
	}
	_, err = tx.Exec(ctx, `
		UPDATE platform_halts SET message = $2, note = $3, expected_back = $4, updated_at = now(), updated_by = NULLIF($5, '')::uuid
		WHERE id = $1::uuid`, h.ID, h.Message, h.Note, h.ExpectedBack, byUserID)
	if err != nil {
		return fail(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE order_guard SET halt_reason = $1 WHERE id = 1`, h.Message); err != nil {
		return fail(err)
	}
	h, _, err = openHalt(ctx, tx, ks)
	if err != nil {
		return fail(err)
	}
	if c.Notify {
		announce(ctx, tx, notify.HaltUpdated(h))
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return h, nil
}

// EndHalt resumes and tells every user. It returns nil when trading was not
// halted.
func (s *Store) EndHalt(ctx context.Context, byUserID string) (*domain.PlatformHalt, error) {
	fail := func(err error) (*domain.PlatformHalt, error) { return nil, fmt.Errorf("postgres resume: %w", err) }
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // nothing to do after a commit

	ks, err := lockSwitch(ctx, tx)
	if err != nil {
		return fail(err)
	}
	if !ks.Halted {
		return nil, nil
	}
	h, err := adoptHalt(ctx, tx, ks)
	if err != nil {
		return fail(err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE platform_halts SET ended_at = now(), ended_by = NULLIF($2, '')::uuid WHERE id = $1::uuid`, h.ID, byUserID); err != nil {
		return fail(err)
	}
	ended, err := scanHalt(tx.QueryRow(ctx, selectHalts+`WHERE h.id = $1::uuid`, h.ID))
	if err != nil {
		return fail(err)
	}
	var now time.Time
	err = tx.QueryRow(ctx,
		`UPDATE order_guard SET halted = FALSE, halted_at = NULL, halt_reason = '' WHERE id = 1 RETURNING now()`).Scan(&now)
	if err != nil {
		return fail(err)
	}
	announce(ctx, tx, notify.Resumed(ks.Since, now))
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return &ended, nil
}

// HaltByGuard halts for the order guard's own reason (orderguard.State). detail
// is what it found, which only staff read.
func (s *Store) HaltByGuard(ctx context.Context, detail string) error {
	_, _, err := s.StartHalt(ctx, domain.NewHalt{
		Kind: domain.HaltIncident, Source: domain.HaltByGuard,
		Message: domain.GuardHaltMessage, Note: redact.Text(detail, domain.MaxHaltNote),
	}, "")
	return err
}

// Halts are the halts, the latest first.
func (s *Store) Halts(ctx context.Context, limit int) ([]domain.PlatformHalt, error) {
	halts := make([]domain.PlatformHalt, 0)
	err := s.snapshot(ctx, func(q querier) error {
		rows, err := q.Query(ctx, selectHalts+`ORDER BY h.started_at DESC LIMIT $1`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			h, err := scanHalt(rows)
			if err != nil {
				return err
			}
			halts = append(halts, h)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// A halt that holds with no record of it is listed all the same.
		current, err := currentHalt(ctx, q)
		if err != nil {
			return err
		}
		if current != nil && current.ID == "" && limit > 0 {
			halts = append([]domain.PlatformHalt{*current}, halts...)
			halts = halts[:min(len(halts), limit)]
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres list halts: %w", err)
	}
	return halts, nil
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

// AllWaitingOpens counts what WaitingOpens counts, over every user: what can
// open once a halt ends.
func (s *Store) AllWaitingOpens(ctx context.Context) (domain.WaitingOpens, error) {
	var n domain.WaitingOpens
	err := s.pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM deals d WHERE d.state = $1 AND d.expires_at > NOW()
				AND NOT EXISTS (SELECT 1 FROM work_orders w WHERE w.deal_id = d.id)),
			(SELECT COUNT(*) FROM work_orders w WHERE w.phase = $2 AND w.state <> $3
				AND (w.entry_terms->>'expires_at')::timestamptz > NOW())`,
		domain.DealStateArmed, domain.WorkEntry, domain.WorkEnded).Scan(&n.Trades, &n.Entries)
	if err != nil {
		return domain.WaitingOpens{}, fmt.Errorf("postgres count waiting opens: %w", err)
	}
	return n, nil
}
