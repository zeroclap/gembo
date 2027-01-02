package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	"github.com/zeroclap/gembo/internal/store"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #356.

// inboxPass runs one pass of notifier.
func inboxPass(t *testing.T, ps *pgstore.Store) store.NotifyPass {
	t.Helper()
	pass, err := ps.NotifyPass(context.Background(), 100, notify.FromEvents)
	if err != nil {
		t.Fatal(err)
	}
	return pass
}

// inbox is everything a user has, the newest first.
func inbox(t *testing.T, ps *pgstore.Store, userID string) []domain.Notification {
	t.Helper()
	page, err := ps.ListNotifications(context.Background(), userID, store.NotificationQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return page.Notifications
}

func raise(t *testing.T, ps *pgstore.Store, userID, key string, change ...func(*domain.Notification)) {
	t.Helper()
	n := domain.Notification{UserID: userID, Topic: domain.TopicDealExpired, Title: key, DedupeKey: key}
	for _, f := range change {
		f(&n)
	}
	if err := notify.Raise(context.Background(), ps, n); err != nil {
		t.Fatal(err)
	}
}

func otherUser(t *testing.T, ps *pgstore.Store) string {
	t.Helper()
	u := domain.User{Email: "other@example.test", PasswordHash: "not-a-hash"}
	if err := ps.CreateUser(context.Background(), &u); err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestRaisingTwiceStoresOne(t *testing.T) {
	ps, p := ordersFixture(t)
	raise(t, ps, p.UserID, "k")
	raise(t, ps, p.UserID, "k")
	if got := inbox(t, ps, p.UserID); len(got) != 0 {
		t.Fatalf("listed before notifier numbered it: %+v", got)
	}
	inboxPass(t, ps)
	raise(t, ps, p.UserID, "k", func(n *domain.Notification) { n.Title = "again" })
	inboxPass(t, ps)
	got := inbox(t, ps, p.UserID)
	if len(got) != 1 || got[0].Title != "k" || got[0].Number < 1 || got[0].ID == "" || got[0].ReadAt != nil ||
		got[0].Severity != domain.SeverityInfo || got[0].CreatedAt.IsZero() || string(got[0].Data) != "{}" {
		t.Errorf("inbox %+v", got)
	}
}

func TestAUserNeverReadsAnothersNotifications(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	raise(t, ps, p.UserID, "mine")
	raise(t, ps, other, "theirs")
	inboxPass(t, ps)

	mine, theirs := inbox(t, ps, p.UserID), inbox(t, ps, other)
	if len(mine) != 1 || mine[0].Title != "mine" || len(theirs) != 1 || theirs[0].Title != "theirs" {
		t.Fatalf("mine %+v, theirs %+v", mine, theirs)
	}
	if n, err := ps.GetNotification(ctx, p.UserID, theirs[0].ID); n != nil || err != nil {
		t.Errorf("read another's: %+v, %v", n, err)
	}
	if n, err := ps.GetNotification(ctx, p.UserID, mine[0].ID); err != nil || n == nil || n.Title != "mine" {
		t.Errorf("read mine: %+v, %v", n, err)
	}
	// Naming one of another's marks nothing, not even the user's own.
	marked, err := ps.MarkNotificationsRead(ctx, p.UserID, []string{mine[0].ID, theirs[0].ID})
	if !errors.Is(err, store.ErrNotificationNotFound) || marked != 0 {
		t.Errorf("marked %d, %v", marked, err)
	}
	if inbox(t, ps, p.UserID)[0].ReadAt != nil || inbox(t, ps, other)[0].ReadAt != nil {
		t.Error("something was marked")
	}
	if n, err := ps.MarkAllNotificationsRead(ctx, p.UserID); n != 1 || err != nil {
		t.Errorf("all: %d, %v", n, err)
	}
	if inbox(t, ps, other)[0].ReadAt != nil {
		t.Error("another's was marked")
	}
}

func TestMarkingRead(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	raise(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "b")
	inboxPass(t, ps)
	got := inbox(t, ps, p.UserID)
	id := got[0].ID
	if n, err := ps.MarkNotificationsRead(ctx, p.UserID, []string{id, id}); n != 1 || err != nil {
		t.Fatalf("marked %d, %v", n, err)
	}
	if n, err := ps.MarkNotificationsRead(ctx, p.UserID, []string{id}); n != 0 || err != nil {
		t.Errorf("marked again %d, %v", n, err)
	}
	page, err := ps.ListNotifications(ctx, p.UserID, store.NotificationQuery{Unread: true, Limit: 10})
	if err != nil || len(page.Notifications) != 1 || page.Notifications[0].ID == id || page.Unread != 1 {
		t.Errorf("unread %+v: %v", page, err)
	}
}

func TestNotificationsArePagedAndFiltered(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	severities := []domain.Severity{domain.SeverityInfo, domain.SeverityCritical, domain.SeverityWarning, domain.SeverityInfo, domain.SeverityCritical}
	for i, severity := range severities {
		raise(t, ps, p.UserID, fmt.Sprint(i), func(n *domain.Notification) { n.Severity = severity })
	}
	inboxPass(t, ps)

	titles := func(q store.NotificationQuery) (string, int64) {
		t.Helper()
		page, err := ps.ListNotifications(ctx, p.UserID, q)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, n := range page.Notifications {
			out = append(out, n.Title)
		}
		return strings.Join(out, " "), page.Next
	}
	newest, next := titles(store.NotificationQuery{Limit: 2})
	if newest != "4 3" || next == 0 {
		t.Errorf("first page %q, next %d", newest, next)
	}
	older, next := titles(store.NotificationQuery{Limit: 2, Before: next})
	if older != "2 1" || next == 0 {
		t.Errorf("second page %q, next %d", older, next)
	}
	last, next := titles(store.NotificationQuery{Limit: 2, Before: next})
	if last != "0" || next != 0 {
		t.Errorf("last page %q, next %d", last, next)
	}
	// Forward from the start, in the order they were stored.
	var from int64
	forward, next := titles(store.NotificationQuery{Limit: 3, After: &from})
	if forward != "0 1 2" || next == 0 {
		t.Errorf("forward %q, next %d", forward, next)
	}
	if rest, next := titles(store.NotificationQuery{Limit: 3, After: &next}); rest != "3 4" || next != 0 {
		t.Errorf("rest %q, next %d", rest, next)
	}
	if got, _ := titles(store.NotificationQuery{Limit: 10, Severity: domain.SeverityWarning}); got != "4 2 1" {
		t.Errorf("warning and worse %q", got)
	}
	if got, _ := titles(store.NotificationQuery{Limit: 10, Severity: domain.SeverityCritical}); got != "4 1" {
		t.Errorf("critical %q", got)
	}
}

// closedEvent writes that the position closed, as position-manager does.
func closedEvent(t *testing.T, ps *pgstore.Store, p *domain.Position, reason domain.CloseReason) {
	t.Helper()
	p.Status, p.CloseReason = domain.PositionStatusClosed, reason
	e := dealEventFor(p, domain.EventClosed)
	e.Payload, _ = json.Marshal(domain.ClosedEvent{CloseReason: reason})
	if err := ps.UpdatePosition(context.Background(), p, e); err != nil {
		t.Fatal(err)
	}
}

func TestAPassTurnsDealEventsIntoNotifications(t *testing.T) {
	ps, p := ordersFixture(t)
	closedEvent(t, ps, p, domain.CloseReasonStopLoss)
	pass := inboxPass(t, ps)
	// The position's "created" event is read too, and says nothing.
	if pass.Events != 2 || len(pass.Stored) != 1 || pass.Numbered != 1 || len(pass.Failed) != 0 {
		t.Fatalf("pass %+v", pass)
	}
	got := inbox(t, ps, p.UserID)
	if len(got) != 1 || got[0].Topic != domain.TopicPositionClosed || got[0].Severity != domain.SeverityWarning ||
		got[0].PositionID != p.ID || got[0].DealID == "" || got[0].Symbol != "BTC/USDT:USDT" ||
		!strings.Contains(got[0].Body, "long gate, short okx") {
		t.Fatalf("inbox %+v", got)
	}
	if again := inboxPass(t, ps); again.Events != 0 || again.Numbered != 0 {
		t.Errorf("a second pass %+v", again)
	}
	status, err := ps.SaveNotifierStatus(context.Background())
	if err != nil || status.Backlog != 0 || status.SeenAt.IsZero() {
		t.Errorf("status %+v: %v", status, err)
	}
}

// A pass that does not finish leaves nothing behind it, and the next one does
// the work once: what a kill of notifier at any moment looks like to the database.
func TestAPassThatIsCutOffIsDoneAgainOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	closedEvent(t, ps, p, domain.CloseReasonNormal)
	ctx, cancel := context.WithCancel(context.Background())
	_, err := ps.NotifyPass(ctx, 100, func(events []domain.NotifiableEvent) []domain.EventNotification {
		cancel()
		return notify.FromEvents(events)
	})
	if err == nil {
		t.Fatal("a cut off pass reported success")
	}
	if status, err := ps.SaveNotifierStatus(context.Background()); err != nil || status.Backlog != 2 {
		t.Errorf("backlog %+v: %v", status, err)
	}
	inboxPass(t, ps)
	inboxPass(t, ps)
	if got := inbox(t, ps, p.UserID); len(got) != 1 {
		t.Errorf("inbox %+v", got)
	}
}

func TestPassesAtOnceStoreAndNumberEachOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	for range 20 {
		e := dealEventFor(p, domain.EventCloseFailed)
		e.Payload = json.RawMessage(`{"error":"x"}`)
		if err := ps.AppendDealEvents(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				if _, err := ps.NotifyPass(context.Background(), 3, notify.FromEvents); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	got := inbox(t, ps, p.UserID)
	numbers := map[int64]bool{}
	for _, n := range got {
		numbers[n.Number] = true
	}
	if len(got) != 20 || len(numbers) != 20 {
		t.Errorf("%d notifications, %d numbers", len(got), len(numbers))
	}
}

// One notification that the database refuses does not hold back the others, and
// its events stay to be read.
func TestAnUnstorableNotificationKeepsOnlyItsOwnEvents(t *testing.T) {
	ps, p := ordersFixture(t)
	for _, kind := range []domain.DealEventKind{domain.EventCloseFailed, domain.EventCloseNotSent} {
		e := dealEventFor(p, kind)
		if err := ps.AppendDealEvents(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	pass, err := ps.NotifyPass(context.Background(), 100, func(events []domain.NotifiableEvent) []domain.EventNotification {
		made := notify.FromEvents(events)
		made[0].Notification.Severity = "loud"
		return made
	})
	if err != nil || len(pass.Failed) != 1 || len(pass.Stored) != 1 {
		t.Fatalf("pass %+v: %v", pass, err)
	}
	if status, err := ps.SaveNotifierStatus(context.Background()); err != nil || status.Backlog != 1 {
		t.Errorf("backlog %+v: %v", status, err)
	}
	if again := inboxPass(t, ps); len(again.Stored) != 1 {
		t.Errorf("the next pass %+v", again)
	}
}

func TestAHaltAndAResumeAreToldToEveryUser(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	resume := func() {
		t.Helper()
		if _, err := ps.EndHalt(ctx, ""); err != nil {
			t.Fatal(err)
		}
		inboxPass(t, ps)
	}
	halt := func(message string) {
		t.Helper()
		_, _, err := ps.StartHalt(ctx, domain.NewHalt{
			Kind: domain.HaltIncident, Source: domain.HaltByStaff, Message: message, Note: "staff-only note",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		inboxPass(t, ps)
	}
	change := func(message string, again bool) {
		t.Helper()
		if _, err := ps.ChangeHalt(ctx, domain.HaltChange{Message: &message, Notify: again}, ""); err != nil {
			t.Fatal(err)
		}
		inboxPass(t, ps)
	}
	resume()
	if got := inbox(t, ps, p.UserID); len(got) != 0 {
		t.Fatalf("resuming what was not halted: %+v", got)
	}
	halt("news")
	halt("more news") // halted already: nobody is told
	change("changed quietly", false)
	change("changed and told", true)
	resume()
	halt("again")
	for _, user := range []string{p.UserID, other} {
		var topics []domain.NotificationTopic
		var bodies []string
		for _, n := range inbox(t, ps, user) {
			topics, bodies = append(topics, n.Topic), append(bodies, n.Body)
			if strings.Contains(n.Title+n.Body+n.Detail+string(n.Data), "staff-only note") {
				t.Errorf("the note is in %+v", n)
			}
		}
		slices.Reverse(topics)
		slices.Reverse(bodies)
		want := []domain.NotificationTopic{domain.TopicGuardHalted, domain.TopicGuardHalted, domain.TopicGuardResumed, domain.TopicGuardHalted}
		if !slices.Equal(topics, want) {
			t.Fatalf("told %v", topics)
		}
		if !strings.HasPrefix(bodies[0], "news. ") || !strings.HasPrefix(bodies[1], "changed and told. ") {
			t.Errorf("bodies %q", bodies)
		}
	}
}

// The halt is what must not fail.
func TestAHaltDoesNotFailForItsNotificationOrItsRecord(t *testing.T) {
	ps, _, url := ordersFixtureAt(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	halted := func() bool {
		t.Helper()
		ks, err := ps.KillSwitch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ks.Halted
	}
	halt := func(ctx context.Context) error {
		_, _, err := ps.StartHalt(ctx, domain.NewHalt{Kind: domain.HaltIncident, Source: domain.HaltByStaff}, "")
		return err
	}
	resume := func() {
		t.Helper()
		if _, err := ps.EndHalt(ctx, ""); err != nil || halted() {
			t.Fatalf("resume: %v", err)
		}
	}

	for _, table := range []string{"notifications", "platform_halts"} {
		// The table is gone.
		exec(`ALTER TABLE ` + table + ` RENAME TO gone`)
		if err := halt(ctx); err != nil || !halted() {
			t.Fatalf("halt without %s: %v", table, err)
		}
		exec(`ALTER TABLE gone RENAME TO ` + table)
		resume()

		// Something holds the table: the halt waits a moment, not for it.
		exec(`BEGIN`)
		exec(`LOCK TABLE ` + table + ` IN ACCESS EXCLUSIVE MODE`)
		ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := halt(ctx2)
		cancel()
		if err != nil || !halted() {
			t.Fatalf("halt while %s is locked: %v", table, err)
		}
		exec(`ROLLBACK`)
		resume()
	}
}

func TestOldNotificationsAreRemoved(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	raise(t, ps, p.UserID, "a")
	inboxPass(t, ps)
	if n, err := ps.DeleteNotificationsBefore(ctx, time.Now().Add(-time.Hour)); n != 0 || err != nil {
		t.Errorf("removed %d, %v", n, err)
	}
	if n, err := ps.DeleteNotificationsBefore(ctx, time.Now().Add(time.Hour)); n != 1 || err != nil {
		t.Errorf("removed %d, %v", n, err)
	}
	if got := inbox(t, ps, p.UserID); len(got) != 0 {
		t.Errorf("left %+v", got)
	}
}

func TestANotifierThatNeverRanHasNoStatus(t *testing.T) {
	ps, _ := ordersFixture(t)
	status, err := ps.NotifierStatus(context.Background())
	if err != nil || !status.SeenAt.IsZero() {
		t.Errorf("status %+v: %v", status, err)
	}
}

// What happened before there was an inbox is not news.
func TestTheMigrationMarksOldEventsRead(t *testing.T) {
	url := startuptest.Database(t)
	ctx := context.Background()
	ps, err := pgstore.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ps.Close)
	before := fstest.MapFS{}
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() < "030" {
			sql, err := os.ReadFile("migrations/" + e.Name())
			if err != nil {
				t.Fatal(err)
			}
			before[e.Name()] = &fstest.MapFile{Data: sql}
		}
	}
	if err := ps.RunMigrationsFrom(before); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	// By hand: CreateUser writes columns that schema does not have yet.
	var userID string
	err = conn.QueryRow(ctx, `INSERT INTO users (email, password_hash) VALUES ('old@example.test', 'not-a-hash')
		RETURNING id::text`).Scan(&userID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, `
		WITH d AS (
			INSERT INTO deals (user_id, opportunity_key, strategy, origin, state, offer_at_create, request, created_by)
			VALUES ($1, 'k', 'funding', 'operator', 'closed', '{}', '{}', '{}') RETURNING id, user_id
		)
		INSERT INTO deal_events (deal_id, user_id, at, kind, actor, payload)
		SELECT d.id, d.user_id, NOW(), 'closed', '{}', '{}' FROM d`, userID)
	if err != nil {
		t.Fatal(err)
	}

	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}
	if pass := inboxPass(t, ps); pass.Events != 0 {
		t.Errorf("read %d events from before", pass.Events)
	}
	if got, err := ps.ListNotifications(ctx, userID, store.NotificationQuery{Limit: 10}); err != nil || len(got.Notifications) != 0 {
		t.Errorf("inbox %+v: %v", got, err)
	}
}
