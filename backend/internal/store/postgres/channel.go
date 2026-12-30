package postgres

// Where notifications are pushed and each push (issue #358). The delivery table
// is the notifier's queue and the record of what was sent.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// destinationColumns are the columns of notification_destinations d, and what is
// counted of its deliveries, that scanDestination reads. The settings are not
// among them: GetDestination reads them, to send and to change one of them.
const destinationColumns = `d.id, d.user_id, d.kind, d.name, d.target, d.enabled, d.disabled_reason,
	d.min_severity, d.topics, d.minimal, CASE WHEN d.held_until > NOW() THEN d.held_until END,
	d.created_at, d.updated_at,
	(SELECT count(*) FROM notification_deliveries p WHERE p.destination_id = d.id AND p.state IN ('pending', 'sending')),
	(SELECT count(*) FROM notification_deliveries f WHERE f.destination_id = d.id AND f.state = 'failed'
		AND f.created_at > NOW() - interval '24 hours'),
	(SELECT max(s.delivered_at) FROM notification_deliveries s WHERE s.destination_id = d.id AND s.state = 'delivered'),
	COALESCE((SELECT e.last_error FROM notification_deliveries e WHERE e.destination_id = d.id
		AND e.state IN ('pending', 'sending') AND e.last_error <> '' ORDER BY e.severity_rank, e.number LIMIT 1), '')`

func scanDestination(row pgx.Row) (domain.Destination, error) {
	var d domain.Destination
	if err := row.Scan(&d.ID, &d.UserID, &d.Kind, &d.Name, &d.Target, &d.Enabled, &d.DisabledReason,
		&d.MinSeverity, &d.Topics, &d.Minimal, &d.HeldUntil, &d.CreatedAt, &d.UpdatedAt,
		&d.Pending, &d.Failed, &d.LastDeliveredAt, &d.LastError); err != nil {
		return d, err
	}
	d.CreatedAt, d.UpdatedAt = d.CreatedAt.UTC(), d.UpdatedAt.UTC()
	utc(&d.HeldUntil)
	utc(&d.LastDeliveredAt)
	if d.Topics == nil {
		d.Topics = []string{}
	}
	return d, nil
}

// utc puts a time that may be absent in UTC.
func utc(t **time.Time) {
	if *t != nil {
		at := (*t).UTC()
		*t = &at
	}
}

// ListDestinations lists the user's destinations, the oldest first.
func (s *Store) ListDestinations(ctx context.Context, userID string) ([]domain.Destination, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+destinationColumns+` FROM notification_destinations d
		WHERE d.user_id = $1 ORDER BY d.created_at, d.id`, userID)
	if err != nil {
		return nil, fmt.Errorf("postgres list destinations: %w", err)
	}
	defer rows.Close()
	out := []domain.Destination{}
	for rows.Next() {
		d, err := scanDestination(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres list destinations: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list destinations: %w", err)
	}
	return out, nil
}

// GetDestination returns nil when the user has no such destination. Its
// settings, encrypted, are read with it.
func (s *Store) GetDestination(ctx context.Context, userID, id string) (*domain.Destination, error) {
	var settings string
	d, err := scanDestination(withExtra{s.pool.QueryRow(ctx, `SELECT d.settings, `+destinationColumns+`
		FROM notification_destinations d WHERE d.user_id = $1 AND d.id = $2`, userID, id), &settings})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgres get destination: %w", err)
	}
	d.Settings = settings
	return &d, nil
}

// withExtra is a row with one column before those a scanner reads.
type withExtra struct {
	row   pgx.Row
	extra any
}

func (w withExtra) Scan(dest ...any) error { return w.row.Scan(append([]any{w.extra}, dest...)...) }

// CreateDestination stores d, unless its user already has max.
func (s *Store) CreateDestination(ctx context.Context, d *domain.Destination, max int) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One add of a user at a time, so that the count holds.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('gembo.destinations:' || $1))`, d.UserID); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM notification_destinations WHERE user_id = $1`, d.UserID).
			Scan(&count); err != nil {
			return err
		}
		if count >= max {
			return store.ErrTooManyDestinations
		}
		topics := d.Topics
		if topics == nil {
			topics = []string{}
		}
		return tx.QueryRow(ctx, `INSERT INTO notification_destinations
			(user_id, kind, name, target, settings, enabled, min_severity, topics, minimal)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id, created_at, updated_at`,
			d.UserID, string(d.Kind), d.Name, d.Target, d.Settings, d.Enabled, string(d.MinSeverity), topics, d.Minimal).
			Scan(&d.ID, &d.CreatedAt, &d.UpdatedAt)
	})
	if err != nil {
		return fmt.Errorf("postgres create destination: %w", err)
	}
	d.CreatedAt, d.UpdatedAt = d.CreatedAt.UTC(), d.UpdatedAt.UTC()
	return nil
}

// UpdateDestination applies patch to one of the user's destinations, and returns
// nil when there is none.
func (s *Store) UpdateDestination(ctx context.Context, userID, id string, patch store.DestinationPatch) (*domain.Destination, error) {
	sets := []string{"updated_at = clock_timestamp()"}
	args := []any{userID, id}
	set := func(column string, value any) {
		args = append(args, value)
		sets = append(sets, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if patch.Name != nil {
		set("name", *patch.Name)
	}
	if patch.MinSeverity != nil {
		set("min_severity", string(*patch.MinSeverity))
	}
	if patch.Topics != nil {
		set("topics", append([]string{}, *patch.Topics...))
	}
	if patch.Minimal != nil {
		set("minimal", *patch.Minimal)
	}
	hold := false
	if patch.Settings != nil && patch.Target != nil {
		set("settings", *patch.Settings)
		set("target", *patch.Target)
		hold = true
	}
	if patch.Enabled != nil {
		set("enabled", *patch.Enabled)
		sets = append(sets, "disabled_reason = ''")
		hold = hold || *patch.Enabled
	}
	if hold {
		sets = append(sets, "held_until = NULL")
	}
	var found bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE notification_destinations SET `+strings.Join(sets, ", ")+
			` WHERE user_id = $1 AND id = $2`, args...)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		found = true
		if patch.Enabled != nil && !*patch.Enabled {
			return giveUp(ctx, tx, id, "the channel was switched off")
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres update destination: %w", err)
	}
	if !found {
		return nil, nil
	}
	return s.GetDestination(ctx, userID, id)
}

// giveUp fails what waits to be sent to a destination, or is being sent.
func giveUp(ctx context.Context, q execer, destinationID, why string) error {
	_, err := q.Exec(ctx, `UPDATE notification_deliveries
		SET state = 'failed', last_error = $2, claim = NULL, claimed_until = NULL
		WHERE destination_id = $1 AND state IN ('pending', 'sending')`, destinationID, why)
	return err
}

// DeleteDestination removes one of the user's destinations, with its deliveries.
func (s *Store) DeleteDestination(ctx context.Context, userID, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM notification_destinations WHERE user_id = $1 AND id = $2`, userID, id)
	if err != nil {
		return false, fmt.Errorf("postgres delete destination: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RaiseTest stores the notification of a test, read and for one destination.
func (s *Store) RaiseTest(ctx context.Context, destinationID string, n domain.Notification) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, notificationTestInsert, append(notificationArgs(n), n.UserID, destinationID)...).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("postgres raise test notification: %w", err)
	}
	return id, nil
}

// notificationTestInsert stores a test notification: notificationValues, the
// user and the destination.
const notificationTestInsert = `INSERT INTO notifications (user_id, topic, severity, title, body, detail,
		deal_id, position_id, venue, symbol, data, dedupe_key, group_key, occurred_at, only_destination_id, read_at)
	SELECT $14::uuid, ` + notificationValues + `, $15::uuid, NOW() RETURNING id`

// ListDeliveries is where one of the user's notifications was pushed.
func (s *Store) ListDeliveries(ctx context.Context, userID, notificationID string) ([]domain.Delivery, error) {
	rows, err := s.pool.Query(ctx, `SELECT x.id, x.destination_id, d.name, d.kind, x.state, x.attempts,
			CASE WHEN x.state = 'pending' THEN x.next_attempt_at END, x.last_error, x.created_at, x.delivered_at
		FROM notification_deliveries x
		JOIN notifications n ON n.id = x.notification_id
		JOIN notification_destinations d ON d.id = x.destination_id
		WHERE n.user_id = $1 AND n.id = $2 ORDER BY x.created_at, x.id`, userID, notificationID)
	if err != nil {
		return nil, fmt.Errorf("postgres list deliveries: %w", err)
	}
	defer rows.Close()
	out := []domain.Delivery{}
	for rows.Next() {
		var d domain.Delivery
		if err := rows.Scan(&d.ID, &d.DestinationID, &d.Destination, &d.Kind, &d.State, &d.Attempts,
			&d.NextAttemptAt, &d.LastError, &d.CreatedAt, &d.DeliveredAt); err != nil {
			return nil, fmt.Errorf("postgres list deliveries: %w", err)
		}
		d.CreatedAt = d.CreatedAt.UTC()
		utc(&d.NextAttemptAt)
		utc(&d.DeliveredAt)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres list deliveries: %w", err)
	}
	return out, nil
}

// severityRank orders the queue of a destination: a test is sent at once, then
// the critical, the warnings and the rest.
func severityRank(n domain.Notification) int16 {
	switch {
	case n.Topic == domain.TopicChannelTest:
		return -1
	case n.Severity == domain.SeverityCritical:
		return 0
	case n.Severity == domain.SeverityWarning:
		return 1
	}
	return 2
}

// numbered is a notification that just joined the inbox.
type numbered struct {
	domain.Notification
	only  string // the one destination it is for, or ""
	stale bool   // too old to push
}

// queueDeliveries queues each of ns to every destination of its user that wants
// it, and says how many it queued.
func queueDeliveries(ctx context.Context, tx pgx.Tx, ns []numbered) (int, error) {
	var users []string
	for _, n := range ns {
		if !n.stale && !slices.Contains(users, n.UserID) {
			users = append(users, n.UserID)
		}
	}
	if len(users) == 0 {
		return 0, nil
	}
	// The destinations are read under a lock, so that one switched off meanwhile
	// gets nothing that would wait for it to be switched on.
	rows, err := tx.Query(ctx, `SELECT id, user_id, min_severity, topics FROM notification_destinations
		WHERE user_id = ANY($1::uuid[]) AND enabled FOR SHARE`, users)
	if err != nil {
		return 0, fmt.Errorf("read the destinations: %w", err)
	}
	destinations := map[string][]domain.Destination{}
	for rows.Next() {
		d := domain.Destination{Enabled: true}
		if err := rows.Scan(&d.ID, &d.UserID, &d.MinSeverity, &d.Topics); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read a destination: %w", err)
		}
		destinations[d.UserID] = append(destinations[d.UserID], d)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read the destinations: %w", err)
	}

	var notifications, targets []string
	var numbers []int64
	var ranks []int16
	for _, n := range ns {
		if n.stale {
			continue
		}
		for _, d := range destinations[n.UserID] {
			wanted := d.Wants(n.Notification)
			if n.only != "" {
				wanted = d.ID == n.only
			}
			if wanted {
				notifications, targets = append(notifications, n.ID), append(targets, d.ID)
				numbers, ranks = append(numbers, n.Number), append(ranks, severityRank(n.Notification))
			}
		}
	}
	if len(notifications) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO notification_deliveries (notification_id, destination_id, number, severity_rank)
		SELECT * FROM unnest($1::uuid[], $2::uuid[], $3::bigint[], $4::smallint[])
		ON CONFLICT (notification_id, destination_id) DO NOTHING`, notifications, targets, numbers, ranks)
	if err != nil {
		return 0, fmt.Errorf("queue the deliveries: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// claimLock keeps two claims apart, so that no destination is sent to twice at
// once.
const claimLock = `SELECT pg_advisory_xact_lock(hashtext('gembo.notifier.claim'))`

// ClaimDeliveries takes what is due (store.NotifierStore).
func (s *Store) ClaimDeliveries(ctx context.Context, lease time.Duration, limit int) ([]domain.ClaimedDelivery, error) {
	fail := func(err error) ([]domain.ClaimedDelivery, error) {
		return nil, fmt.Errorf("postgres claim deliveries: %w", err)
	}
	// Most of the time nothing waits: ask before opening a transaction.
	var waiting bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notification_deliveries
		WHERE state IN ('pending', 'sending') AND next_attempt_at <= NOW())`).Scan(&waiting)
	if err != nil {
		return fail(err)
	}
	if !waiting || limit < 1 {
		return nil, nil
	}

	var claimed []domain.ClaimedDelivery
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, claimLock); err != nil {
			return err
		}
		// The head of each destination's queue of each severity; of those that
		// are due, the most urgent of each destination that no send holds.
		rows, err := tx.Query(ctx, `
			WITH open AS (
				SELECT id, destination_id, severity_rank, next_attempt_at,
					row_number() OVER (PARTITION BY destination_id, severity_rank ORDER BY number, id) AS position
				FROM notification_deliveries WHERE state IN ('pending', 'sending')
			), due AS (
				SELECT DISTINCT ON (o.destination_id) o.id, o.next_attempt_at
				FROM open o JOIN notification_destinations d ON d.id = o.destination_id
				WHERE o.position = 1 AND o.next_attempt_at <= NOW()
					AND d.enabled AND (d.held_until IS NULL OR d.held_until <= NOW())
					AND NOT EXISTS (SELECT 1 FROM notification_deliveries b
						WHERE b.destination_id = o.destination_id AND b.state = 'sending' AND b.claimed_until > NOW())
				ORDER BY o.destination_id, o.severity_rank
			), taken AS (
				SELECT id FROM due ORDER BY next_attempt_at, id LIMIT $2
			)
			UPDATE notification_deliveries t
			SET state = 'sending', attempts = attempts + 1, claim = gen_random_uuid(),
				claimed_until = NOW() + make_interval(secs => $1)
			FROM taken WHERE t.id = taken.id
				-- Asked again of the row as it is now: it may have been given up,
				-- or finished, since the statement began.
				AND t.state IN ('pending', 'sending') AND t.next_attempt_at <= NOW()
				AND (t.claimed_until IS NULL OR t.claimed_until <= NOW())
			RETURNING t.id, t.claim::text, t.attempts, EXTRACT(EPOCH FROM NOW() - t.created_at)::float8,
				t.notification_id, t.destination_id`, lease.Seconds(), limit)
		if err != nil {
			return err
		}
		var notifications, targets []string
		for rows.Next() {
			var c domain.ClaimedDelivery
			var age float64
			var n, d string
			if err := rows.Scan(&c.ID, &c.Claim, &c.Attempts, &age, &n, &d); err != nil {
				rows.Close()
				return err
			}
			c.Age = time.Duration(age * float64(time.Second))
			claimed = append(claimed, c)
			notifications, targets = append(notifications, n), append(targets, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range claimed {
			n, err := scanNotification(tx.QueryRow(ctx,
				`SELECT `+notificationColumns+` FROM notifications WHERE id = $1`, notifications[i]))
			if err != nil {
				return fmt.Errorf("read notification %s: %w", notifications[i], err)
			}
			claimed[i].Notification = n
			d := &claimed[i].Destination
			if err := tx.QueryRow(ctx, `SELECT id, user_id, kind, name, target, minimal, settings
				FROM notification_destinations WHERE id = $1`, targets[i]).
				Scan(&d.ID, &d.UserID, &d.Kind, &d.Name, &d.Target, &d.Minimal, &d.Settings); err != nil {
				return fmt.Errorf("read destination %s: %w", targets[i], err)
			}
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	return claimed, nil
}

// FinishDelivery records what became of a claimed delivery (store.NotifierStore).
func (s *Store) FinishDelivery(ctx context.Context, c domain.ClaimedDelivery, r domain.DeliveryResult) (bool, error) {
	var applied bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// What changes the destination takes it before its deliveries, as
		// switching it off and removing it do, so that the two cannot deadlock.
		if r.HoldFor > 0 || r.Gone {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM notification_destinations WHERE id = $1 FOR NO KEY UPDATE`,
				c.Destination.ID); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE notification_deliveries
			SET state = $3::text, last_error = $4, claim = NULL, claimed_until = NULL,
				next_attempt_at = NOW() + make_interval(secs => $5),
				delivered_at = CASE WHEN $3::text = 'delivered' THEN NOW() END
			WHERE id = $1 AND claim = $2::uuid AND state = 'sending'`,
			c.ID, c.Claim, string(r.State), r.Error, r.RetryIn.Seconds())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		applied = true
		if r.HoldFor > 0 {
			if _, err := tx.Exec(ctx, `UPDATE notification_destinations
				SET held_until = GREATEST(held_until, NOW() + make_interval(secs => $2))
				WHERE id = $1`, c.Destination.ID, r.HoldFor.Seconds()); err != nil {
				return fmt.Errorf("hold the destination: %w", err)
			}
		}
		if !r.Gone {
			return nil
		}
		// Only the address that answered: the user may have given another one
		// while this one was sent to.
		tag, err = tx.Exec(ctx, `UPDATE notification_destinations
			SET enabled = FALSE, disabled_reason = $3, held_until = NULL, updated_at = clock_timestamp()
			WHERE id = $1 AND settings = $2 AND enabled`, c.Destination.ID, c.Destination.Settings, r.Error)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := giveUp(ctx, tx, c.Destination.ID, "the channel was switched off: "+r.Error); err != nil {
			return fmt.Errorf("give up its deliveries: %w", err)
		}
		if r.Announce != nil {
			if _, err := insertNotification(ctx, tx, *r.Announce); err != nil {
				return fmt.Errorf("tell the user: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("postgres finish delivery: %w", err)
	}
	return applied, nil
}
