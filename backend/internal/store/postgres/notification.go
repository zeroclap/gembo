package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var (
	_ store.NotificationStore = (*Store)(nil)
	_ store.NotifierStore     = (*Store)(nil)
)

// notificationColumns is the columns of notifications that scanNotification reads.
const notificationColumns = `id, user_id, COALESCE(number, 0), topic, severity, title, body, detail,
	COALESCE(deal_id::text, ''), COALESCE(position_id::text, ''), venue, symbol, data,
	dedupe_key, group_key, occurred_at, created_at, read_at`

func scanNotification(row pgx.Row) (domain.Notification, error) {
	var (
		n    domain.Notification
		data []byte
	)
	if err := row.Scan(&n.ID, &n.UserID, &n.Number, &n.Topic, &n.Severity, &n.Title, &n.Body, &n.Detail,
		&n.DealID, &n.PositionID, &n.Venue, &n.Symbol, &data,
		&n.DedupeKey, &n.GroupKey, &n.OccurredAt, &n.CreatedAt, &n.ReadAt); err != nil {
		return n, err
	}
	n.Data = data
	n.OccurredAt, n.CreatedAt = n.OccurredAt.UTC(), n.CreatedAt.UTC()
	if n.ReadAt != nil {
		at := n.ReadAt.UTC()
		n.ReadAt = &at
	}
	return n, nil
}

// The insert of a notification: its values, cast for a SELECT, which Postgres
// infers no parameter type from, and what a user that already has the dedupe key
// gets: nothing.
const (
	notificationInsert = `INSERT INTO notifications (user_id, topic, severity, title, body, detail,
		deal_id, position_id, venue, symbol, data, dedupe_key, group_key, occurred_at)`
	notificationValues = `$1::text, $2::text, $3::text, $4::text, $5::text, NULLIF($6::text, '')::uuid,
		NULLIF($7::text, '')::uuid, $8::text, $9::text, $10::jsonb, $11::text, $12::text, $13::timestamptz`
	notificationOnce = ` ON CONFLICT (user_id, dedupe_key) DO NOTHING`
)

// notificationArgs are the arguments of notificationValues.
func notificationArgs(n domain.Notification) []any {
	data := n.Data
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	return []any{string(n.Topic), string(n.Severity), n.Title, n.Body, n.Detail, n.DealID, n.PositionID,
		n.Venue, n.Symbol, string(data), n.DedupeKey, n.GroupKey, n.OccurredAt}
}

func insertNotification(ctx context.Context, q execer, n domain.Notification) (pgconn.CommandTag, error) {
	return q.Exec(ctx, notificationInsert+` SELECT $14::uuid, `+notificationValues+notificationOnce,
		append(notificationArgs(n), n.UserID)...)
}

// insertForEveryUser stores n once for each user there is.
func insertForEveryUser(ctx context.Context, q execer, n domain.Notification) error {
	_, err := q.Exec(ctx, notificationInsert+` SELECT u.id, `+notificationValues+` FROM users u`+notificationOnce,
		notificationArgs(n)...)
	return err
}

// RaiseNotifications stores ns, all or none.
func (s *Store) RaiseNotifications(ctx context.Context, ns ...domain.Notification) error {
	if len(ns) == 0 {
		return nil
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, n := range ns {
			if _, err := insertNotification(ctx, tx, n); err != nil {
				return fmt.Errorf("%s: %w", n.Topic, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("postgres raise notifications: %w", err)
	}
	return nil
}

// ListNotifications is one page of the user's inbox.
func (s *Store) ListNotifications(ctx context.Context, userID string, q store.NotificationQuery) (store.NotificationPage, error) {
	page := store.NotificationPage{Notifications: []domain.Notification{}}
	fail := func(err error) (store.NotificationPage, error) {
		return store.NotificationPage{}, fmt.Errorf("postgres list notifications: %w", err)
	}
	where, order := `user_id = $1 AND number IS NOT NULL`, "DESC"
	args := []any{userID}
	and := func(condition string, value any) {
		args = append(args, value)
		where += fmt.Sprintf(" AND "+condition, len(args))
	}
	switch {
	case q.After != nil:
		and("number > $%d", *q.After)
		order = "ASC"
	case q.Before > 0:
		and("number < $%d", q.Before)
	}
	if q.Unread {
		where += " AND read_at IS NULL"
	}
	if q.Severity != "" {
		var wanted []string
		for _, severity := range q.Severity.AndWorse() {
			wanted = append(wanted, string(severity))
		}
		and("severity = ANY($%d::text[])", wanted)
	}
	limit := max(q.Limit, 1)
	args = append(args, limit+1) // one more says whether there is a next page

	rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT %s FROM notifications WHERE %s ORDER BY number %s LIMIT $%d`,
		notificationColumns, where, order, len(args)), args...)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return fail(err)
		}
		page.Notifications = append(page.Notifications, n)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if len(page.Notifications) > limit {
		page.Notifications = page.Notifications[:limit]
		page.Next = page.Notifications[limit-1].Number
	}
	err = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL AND number IS NOT NULL`,
		userID).Scan(&page.Unread)
	if err != nil {
		return fail(err)
	}
	return page, nil
}

// GetNotification returns nil when the user has no such notification.
func (s *Store) GetNotification(ctx context.Context, userID, id string) (*domain.Notification, error) {
	n, err := scanNotification(s.pool.QueryRow(ctx,
		`SELECT `+notificationColumns+` FROM notifications WHERE user_id = $1 AND id = $2 AND number IS NOT NULL`,
		userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get notification: %w", err)
	}
	return &n, nil
}

// MarkNotificationsRead marks all of the named notifications read, or none when
// one of them is not the user's.
func (s *Store) MarkNotificationsRead(ctx context.Context, userID string, ids []string) (int, error) {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var marked int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var found int
		err := tx.QueryRow(ctx,
			`SELECT count(*) FROM notifications WHERE user_id = $1 AND id = ANY($2::uuid[]) AND number IS NOT NULL`,
			userID, ids).Scan(&found)
		if err != nil {
			return err
		}
		if found != len(ids) {
			return store.ErrNotificationNotFound
		}
		tag, err := tx.Exec(ctx,
			`UPDATE notifications SET read_at = NOW() WHERE user_id = $1 AND id = ANY($2::uuid[]) AND read_at IS NULL`,
			userID, ids)
		if err != nil {
			return err
		}
		marked = int(tag.RowsAffected())
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("postgres mark notifications read: %w", err)
	}
	return marked, nil
}

// MarkAllNotificationsRead marks every unread notification of the inbox read.
func (s *Store) MarkAllNotificationsRead(ctx context.Context, userID string) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE notifications SET read_at = NOW() WHERE user_id = $1 AND read_at IS NULL AND number IS NOT NULL`, userID)
	if err != nil {
		return 0, fmt.Errorf("postgres mark all notifications read: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// NotifierStatus is notifier's last heartbeat, and zero when it never ran.
func (s *Store) NotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	var status domain.NotifierStatus
	err := s.pool.QueryRow(ctx, `SELECT seen_at, backlog, delivery_backlog FROM notifier_status WHERE id = 1`).
		Scan(&status.SeenAt, &status.Backlog, &status.DeliveryBacklog)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NotifierStatus{}, nil
	}
	if err != nil {
		return domain.NotifierStatus{}, fmt.Errorf("postgres read notifier status: %w", err)
	}
	status.SeenAt = status.SeenAt.UTC()
	return status, nil
}

// SaveNotifierStatus stores the heartbeat, with the backlog as it is now.
func (s *Store) SaveNotifierStatus(ctx context.Context) (domain.NotifierStatus, error) {
	var status domain.NotifierStatus
	err := s.pool.QueryRow(ctx, `
		INSERT INTO notifier_status (id, seen_at, backlog, delivery_backlog)
		VALUES (1, NOW(), (SELECT count(*) FROM deal_events WHERE notified_at IS NULL),
			(SELECT count(*) FROM notification_deliveries WHERE state IN ('pending', 'sending')))
		ON CONFLICT (id) DO UPDATE SET seen_at = EXCLUDED.seen_at, backlog = EXCLUDED.backlog,
			delivery_backlog = EXCLUDED.delivery_backlog
		RETURNING seen_at, backlog, delivery_backlog`).Scan(&status.SeenAt, &status.Backlog, &status.DeliveryBacklog)
	if err != nil {
		return domain.NotifierStatus{}, fmt.Errorf("postgres save notifier status: %w", err)
	}
	status.SeenAt = status.SeenAt.UTC()
	return status, nil
}

// DeleteNotificationsBefore removes the notifications stored before t.
func (s *Store) DeleteNotificationsBefore(ctx context.Context, t time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM notifications WHERE created_at < $1`, t)
	if err != nil {
		return 0, fmt.Errorf("postgres delete old notifications: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// notifierLock is the advisory lock that keeps two passes of notifier apart, so
// that numbers are given in the order the inbox gets them.
const notifierLock = `SELECT pg_advisory_xact_lock(hashtext('gembo.notifier'))`

// NotifyPass is one pass of notifier (store.NotifierStore).
func (s *Store) NotifyPass(ctx context.Context, limit int, render func([]domain.NotifiableEvent) []domain.EventNotification) (store.NotifyPass, error) {
	var pass store.NotifyPass
	fail := func(err error) (store.NotifyPass, error) {
		return store.NotifyPass{}, fmt.Errorf("postgres notify pass: %w", err)
	}
	// Most passes have nothing to do: ask before opening a transaction.
	var waiting bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM deal_events WHERE notified_at IS NULL)
		OR EXISTS (SELECT 1 FROM notifications WHERE number IS NULL)`).Scan(&waiting)
	if err != nil {
		return fail(err)
	}
	if !waiting {
		return pass, nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // nothing to do after a commit
	if _, err := tx.Exec(ctx, notifierLock); err != nil {
		return fail(err)
	}

	events, err := unreadEvents(ctx, tx, limit)
	if err != nil {
		return fail(err)
	}
	if len(events) > 0 {
		unstored := map[int64]bool{}
		for _, made := range render(events) {
			n := made.Notification
			var added bool
			// A savepoint of its own: a notification that cannot be stored must
			// not hold back the others.
			err := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
				tag, err := insertNotification(ctx, savepoint, n)
				added = err == nil && tag.RowsAffected() == 1
				return err
			})
			switch {
			case ctx.Err() != nil:
				return fail(ctx.Err())
			case err != nil:
				pass.Failed = append(pass.Failed, fmt.Errorf("%s of deal events %v: %w", n.Topic, made.EventIDs, err))
				for _, id := range made.EventIDs {
					unstored[id] = true
				}
			case added:
				pass.Stored = append(pass.Stored, n.OccurredAt)
			}
		}
		var read []int64
		for _, e := range events {
			if !unstored[e.ID] {
				read = append(read, e.ID)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE deal_events SET notified_at = NOW() WHERE id = ANY($1)`, read); err != nil {
			return fail(fmt.Errorf("mark the events read: %w", err))
		}
		pass.Events = len(events)
	}

	// The CTE calls a volatile function, so it is run once, in its order.
	rows, err := tx.Query(ctx, `
		WITH numbered AS (
			SELECT id, nextval('notification_numbers') AS number
			FROM (SELECT id FROM notifications WHERE number IS NULL ORDER BY created_at, id) AS waiting
		)
		UPDATE notifications n SET number = numbered.number FROM numbered WHERE n.id = numbered.id
		RETURNING n.id, n.user_id, n.topic, n.severity, n.number, COALESCE(n.only_destination_id::text, ''),
			n.occurred_at < NOW() - make_interval(secs => $1)`, domain.MaxPushAge.Seconds())
	if err != nil {
		return fail(fmt.Errorf("number the notifications: %w", err))
	}
	var joined []numbered
	for rows.Next() {
		var n numbered
		if err := rows.Scan(&n.ID, &n.UserID, &n.Topic, &n.Severity, &n.Number, &n.only, &n.stale); err != nil {
			rows.Close()
			return fail(fmt.Errorf("number the notifications: %w", err))
		}
		joined = append(joined, n)
	}
	if err := rows.Err(); err != nil {
		return fail(fmt.Errorf("number the notifications: %w", err))
	}
	pass.Numbered = len(joined)
	if pass.Queued, err = queueDeliveries(ctx, tx, joined); err != nil {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return pass, nil
}

// unreadEvents are the oldest deal events that notifier has not read.
func unreadEvents(ctx context.Context, q querier, limit int) ([]domain.NotifiableEvent, error) {
	rows, err := q.Query(ctx, `
		SELECT e.id, e.deal_id, e.user_id, COALESCE(e.position_id::text, ''), e.at, e.kind, e.actor, e.v, e.payload, e.derived,
			COALESCE(p.symbol, d.request->>'symbol', ''),
			COALESCE(p.long_exchange_id, d.request->>'long_exchange_id', ''),
			COALESCE(p.short_exchange_id, d.request->>'short_exchange_id', ''),
			EXISTS (SELECT 1 FROM work_orders w WHERE w.deal_id = e.deal_id)
		FROM deal_events e
		JOIN deals d ON d.id = e.deal_id
		LEFT JOIN positions p ON p.id = e.position_id
		WHERE e.notified_at IS NULL
		ORDER BY e.id
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list unread deal events: %w", err)
	}
	defer rows.Close()
	var events []domain.NotifiableEvent
	for rows.Next() {
		var (
			e              domain.NotifiableEvent
			actor, payload []byte
		)
		if err := rows.Scan(&e.ID, &e.DealID, &e.UserID, &e.PositionID, &e.At, &e.Kind, &actor, &e.V, &payload, &e.Derived,
			&e.Symbol, &e.LongExchangeID, &e.ShortExchangeID, &e.HasRules); err != nil {
			return nil, fmt.Errorf("scan deal event: %w", err)
		}
		if err := json.Unmarshal(actor, &e.Actor); err != nil {
			// A message does not depend on who acted: an actor that cannot be
			// read does not keep it from the user.
			e.Actor = domain.Actor{}
		}
		e.Payload = payload
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list unread deal events: %w", err)
	}
	return events, nil
}
