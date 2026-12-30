package postgres_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/store"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #358.

func channel(t *testing.T, ps *pgstore.Store, userID, name string, change ...func(*domain.Destination)) domain.Destination {
	t.Helper()
	d := domain.Destination{
		UserID: userID, Kind: domain.ChannelWebhook, Name: name, Target: "hooks.example.com/…" + name,
		Settings: "sealed " + name, Enabled: true, MinSeverity: domain.SeverityInfo,
	}
	for _, f := range change {
		f(&d)
	}
	if err := ps.CreateDestination(context.Background(), &d, 100); err != nil {
		t.Fatal(err)
	}
	return d
}

func claim(t *testing.T, ps *pgstore.Store, lease time.Duration) []domain.ClaimedDelivery {
	t.Helper()
	got, err := ps.ClaimDeliveries(context.Background(), lease, 100)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// titles is what was claimed, "destination:title", in a fixed order.
func titles(claimed []domain.ClaimedDelivery) []string {
	out := []string{}
	for _, c := range claimed {
		out = append(out, c.Destination.Name+":"+c.Notification.Title)
	}
	slices.Sort(out)
	return out
}

func finish(t *testing.T, ps *pgstore.Store, c domain.ClaimedDelivery, r domain.DeliveryResult) bool {
	t.Helper()
	applied, err := ps.FinishDelivery(context.Background(), c, r)
	if err != nil {
		t.Fatal(err)
	}
	return applied
}

var delivered = domain.DeliveryResult{State: domain.DeliveryDelivered}

// drain delivers everything that is due, one destination's one after another,
// and says the order they went in, by destination.
func drain(t *testing.T, ps *pgstore.Store) map[string][]string {
	t.Helper()
	order := map[string][]string{}
	for range 100 {
		claimed := claim(t, ps, time.Minute)
		if len(claimed) == 0 {
			return order
		}
		for _, c := range claimed {
			order[c.Destination.Name] = append(order[c.Destination.Name], c.Notification.Title)
			finish(t, ps, c, delivered)
		}
	}
	t.Fatal("the queue never emptied")
	return nil
}

func deliveriesOf(t *testing.T, ps *pgstore.Store, userID, title string) map[string]domain.Delivery {
	t.Helper()
	for _, n := range inbox(t, ps, userID) {
		if n.Title != title {
			continue
		}
		list, err := ps.ListDeliveries(context.Background(), userID, n.ID)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]domain.Delivery{}
		for _, d := range list {
			out[d.Destination] = d
		}
		return out
	}
	t.Fatalf("no notification %q", title)
	return nil
}

func stored(t *testing.T, ps *pgstore.Store, userID, id string) domain.Destination {
	t.Helper()
	d, err := ps.GetDestination(context.Background(), userID, id)
	if err != nil || d == nil {
		t.Fatalf("destination %s: %+v, %v", id, d, err)
	}
	return *d
}

func severity(s domain.Severity) func(*domain.Notification) {
	return func(n *domain.Notification) { n.Severity = s }
}

func TestDestinationsAreAUsersOwn(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	mine := channel(t, ps, p.UserID, "mine", func(d *domain.Destination) {
		d.Topics, d.Minimal, d.MinSeverity = []string{"position.*"}, true, domain.SeverityWarning
	})
	theirs := channel(t, ps, other, "theirs")

	list, err := ps.ListDestinations(ctx, p.UserID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list %+v, %v", list, err)
	}
	got := list[0]
	if got.ID != mine.ID || got.Name != "mine" || got.Kind != domain.ChannelWebhook || !got.Enabled || !got.Minimal ||
		got.MinSeverity != domain.SeverityWarning || !slices.Equal(got.Topics, []string{"position.*"}) ||
		got.Settings != "" || got.HeldUntil != nil || got.CreatedAt.IsZero() || got.Pending != 0 {
		t.Errorf("listed %+v", got)
	}
	if d := stored(t, ps, p.UserID, mine.ID); d.Settings != "sealed mine" || d.Target != got.Target {
		t.Errorf("read %+v", d)
	}
	if d, err := ps.GetDestination(ctx, p.UserID, theirs.ID); d != nil || err != nil {
		t.Errorf("read another's: %+v, %v", d, err)
	}
	name := "taken"
	if d, err := ps.UpdateDestination(ctx, p.UserID, theirs.ID, store.DestinationPatch{Name: &name}); d != nil || err != nil {
		t.Errorf("changed another's: %+v, %v", d, err)
	}
	if ok, err := ps.DeleteDestination(ctx, p.UserID, theirs.ID); ok || err != nil {
		t.Errorf("removed another's: %v, %v", ok, err)
	}
	if d := stored(t, ps, other, theirs.ID); d.Name != "theirs" {
		t.Errorf("theirs %+v", d)
	}

	critical, off, off2 := domain.SeverityCritical, false, false
	topics := []string{}
	d, err := ps.UpdateDestination(ctx, p.UserID, mine.ID, store.DestinationPatch{
		Name: &name, Enabled: &off, MinSeverity: &critical, Topics: &topics, Minimal: &off2,
	})
	if err != nil || d.Name != "taken" || d.Enabled || d.Minimal || d.MinSeverity != critical || len(d.Topics) != 0 ||
		d.Settings != "sealed mine" || !d.UpdatedAt.After(mine.UpdatedAt) {
		t.Errorf("changed %+v, %v", d, err)
	}
	if ok, err := ps.DeleteDestination(ctx, p.UserID, mine.ID); !ok || err != nil {
		t.Errorf("removed: %v, %v", ok, err)
	}
}

func TestAUserHasSoManyDestinationsAndNoMore(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	const max = 3
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			d := domain.Destination{UserID: p.UserID, Kind: domain.ChannelWebhook, Name: "a", MinSeverity: domain.SeverityInfo}
			errs[i] = ps.CreateDestination(ctx, &d, max)
		})
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		switch {
		case err == nil:
			made++
		case !errors.Is(err, store.ErrTooManyDestinations):
			t.Fatal(err)
		}
	}
	if list, err := ps.ListDestinations(ctx, p.UserID); err != nil || len(list) != max || made != max {
		t.Errorf("made %d, stored %d, %v", made, len(list), err)
	}
}

// What joins the inbox is queued for each channel of its user that wants it, in
// the same pass.
func TestANotificationIsQueuedForTheChannelsThatWantIt(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	channel(t, ps, p.UserID, "all")
	channel(t, ps, p.UserID, "urgent", func(d *domain.Destination) { d.MinSeverity = domain.SeverityCritical })
	channel(t, ps, p.UserID, "positions", func(d *domain.Destination) { d.Topics = []string{"position.*"} })
	channel(t, ps, p.UserID, "off", func(d *domain.Destination) { d.Enabled = false })
	channel(t, ps, other, "theirs")

	raise(t, ps, p.UserID, "expired")
	raise(t, ps, p.UserID, "closed", severity(domain.SeverityCritical),
		func(n *domain.Notification) { n.Topic = "position.close_failed" })
	raise(t, ps, p.UserID, "old", func(n *domain.Notification) { n.OccurredAt = time.Now().Add(-domain.MaxPushAge - time.Minute) })
	pass := inboxPass(t, ps)
	if pass.Numbered != 3 || pass.Queued != 4 {
		t.Errorf("pass %+v", pass)
	}
	for title, want := range map[string][]string{
		"expired": {"all"},
		"closed":  {"all", "positions", "urgent"},
		"old":     {}, // listed, and not pushed
	} {
		got := []string{}
		for name, d := range deliveriesOf(t, ps, p.UserID, title) {
			got = append(got, name)
			if d.State != domain.DeliveryPending || d.Attempts != 0 || d.NextAttemptAt == nil || d.DeliveredAt != nil ||
				d.Kind != domain.ChannelWebhook || d.CreatedAt.IsZero() {
				t.Errorf("%s to %s: %+v", title, name, d)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s is queued for %v, want %v", title, got, want)
		}
	}
	if list, err := ps.ListDeliveries(ctx, other, inbox(t, ps, p.UserID)[0].ID); err != nil || len(list) != 0 {
		t.Errorf("another reads %+v, %v", list, err)
	}
	status, err := ps.SaveNotifierStatus(ctx)
	if err != nil || status.DeliveryBacklog != 4 {
		t.Errorf("status %+v, %v", status, err)
	}
	if status, err = ps.NotifierStatus(ctx); err != nil || status.DeliveryBacklog != 4 {
		t.Errorf("status %+v, %v", status, err)
	}
	// Nothing is queued again for what was already numbered.
	if pass := inboxPass(t, ps); pass.Queued != 0 {
		t.Errorf("a second pass %+v", pass)
	}
}

// A channel is sent one at a time, the critical first and the oldest of each
// severity first.
func TestAChannelIsSentOneAtATimeTheMostUrgentFirst(t *testing.T) {
	ps, p := ordersFixture(t)
	channel(t, ps, p.UserID, "a")
	channel(t, ps, p.UserID, "b", func(d *domain.Destination) { d.MinSeverity = domain.SeverityWarning })
	for _, n := range []struct {
		title string
		s     domain.Severity
	}{
		{"info", domain.SeverityInfo}, {"warning", domain.SeverityWarning},
		{"critical 1", domain.SeverityCritical}, {"critical 2", domain.SeverityCritical},
	} {
		raise(t, ps, p.UserID, n.title, severity(n.s))
		inboxPass(t, ps)
	}

	first := claim(t, ps, time.Minute)
	if got := titles(first); !slices.Equal(got, []string{"a:critical 1", "b:critical 1"}) {
		t.Fatalf("claimed %v", got)
	}
	c := first[0]
	if c.Claim == "" || c.Attempts != 1 || c.Age < 0 || c.Notification.ID == "" || c.Notification.Severity != domain.SeverityCritical ||
		c.Destination.ID == "" || c.Destination.Settings == "" || c.Destination.UserID != p.UserID {
		t.Errorf("claimed %+v", c)
	}
	// Both channels are being sent to: nothing else of theirs is taken.
	if got := claim(t, ps, time.Minute); len(got) != 0 {
		t.Fatalf("claimed beside a send: %v", titles(got))
	}
	for _, c := range first {
		finish(t, ps, c, delivered)
	}
	order := drain(t, ps)
	if !slices.Equal(order["a"], []string{"critical 2", "warning", "info"}) ||
		!slices.Equal(order["b"], []string{"critical 2", "warning"}) {
		t.Errorf("order %v", order)
	}
	got := deliveriesOf(t, ps, p.UserID, "critical 1")["a"]
	if got.State != domain.DeliveryDelivered || got.DeliveredAt == nil || got.NextAttemptAt != nil || got.Attempts != 1 {
		t.Errorf("delivered %+v", got)
	}
}

// One that waits for another try holds back those of its severity, and no
// other.
func TestAFailedSendIsNotOvertakenByItsOwnKind(t *testing.T) {
	ps, p := ordersFixture(t)
	a := channel(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "critical 1", severity(domain.SeverityCritical))
	inboxPass(t, ps)
	first := claim(t, ps, time.Minute)
	finish(t, ps, first[0], domain.DeliveryResult{State: domain.DeliveryPending, Error: "HTTP 503", RetryIn: time.Hour})
	raise(t, ps, p.UserID, "critical 2", severity(domain.SeverityCritical))
	raise(t, ps, p.UserID, "info", severity(domain.SeverityInfo))
	inboxPass(t, ps)
	if order := drain(t, ps); !slices.Equal(order["a"], []string{"info"}) {
		t.Errorf("sent %v", order)
	}
	if d := stored(t, ps, p.UserID, a.ID); d.Pending != 2 || d.LastError != "HTTP 503" || d.LastDeliveredAt == nil || d.Failed != 0 {
		t.Errorf("the channel says %+v", d)
	}
}

// A sender that dies leaves its claim to run out, and the delivery is taken
// again. What it says afterwards changes nothing.
func TestAClaimThatRunsOutIsTakenAgain(t *testing.T) {
	ps, p := ordersFixture(t)
	channel(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "one")
	inboxPass(t, ps)
	dead := claim(t, ps, 10*time.Millisecond)
	if len(dead) != 1 {
		t.Fatalf("claimed %v", titles(dead))
	}
	time.Sleep(30 * time.Millisecond)
	again := claim(t, ps, time.Minute)
	if len(again) != 1 || again[0].ID != dead[0].ID || again[0].Claim == dead[0].Claim || again[0].Attempts != 2 {
		t.Fatalf("claimed again %+v", again)
	}
	if finish(t, ps, dead[0], domain.DeliveryResult{State: domain.DeliveryFailed, Error: "late"}) {
		t.Error("a claim that had run out was recorded")
	}
	if !finish(t, ps, again[0], delivered) {
		t.Error("the claim in hand was not recorded")
	}
	if got := deliveriesOf(t, ps, p.UserID, "one")["a"]; got.State != domain.DeliveryDelivered || got.LastError != "" {
		t.Errorf("delivery %+v", got)
	}
}

func TestAReceiverThatAsksToBeLeftIsHeld(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	a := channel(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "critical", severity(domain.SeverityCritical))
	raise(t, ps, p.UserID, "info")
	inboxPass(t, ps)
	c := claim(t, ps, time.Minute)
	finish(t, ps, c[0], domain.DeliveryResult{State: domain.DeliveryPending, Error: "HTTP 429", RetryIn: time.Hour, HoldFor: time.Hour})
	if got := claim(t, ps, time.Minute); len(got) != 0 {
		t.Fatalf("sent while held: %v", titles(got))
	}
	if d := stored(t, ps, p.UserID, a.ID); d.HeldUntil == nil || time.Until(*d.HeldUntil) < 50*time.Minute {
		t.Errorf("held until %v", d.HeldUntil)
	}
	// A new address is another receiver.
	settings, target := "sealed new", "new.example.com"
	d, err := ps.UpdateDestination(ctx, p.UserID, a.ID, store.DestinationPatch{Settings: &settings, Target: &target})
	if err != nil || d.HeldUntil != nil || d.Settings != settings || d.Target != target {
		t.Fatalf("changed %+v, %v", d, err)
	}
	if got := titles(claim(t, ps, time.Minute)); !slices.Equal(got, []string{"a:info"}) {
		t.Errorf("claimed %v", got)
	}
}

// A receiver that answers that it is gone is switched off, its queue is given
// up and the others are told.
func TestAGoneReceiverIsSwitchedOffAndTheOthersAreTold(t *testing.T) {
	ps, p := ordersFixture(t)
	gone := channel(t, ps, p.UserID, "gone")
	channel(t, ps, p.UserID, "other", func(d *domain.Destination) { d.Topics = []string{"position.*"} })
	raise(t, ps, p.UserID, "one", func(n *domain.Notification) { n.Topic = "position.closed" })
	raise(t, ps, p.UserID, "two")
	inboxPass(t, ps)

	var c domain.ClaimedDelivery
	for _, x := range claim(t, ps, time.Minute) {
		if x.Destination.ID == gone.ID {
			c = x
		} else {
			finish(t, ps, x, delivered)
		}
	}
	notice := notify.ChannelDisabled(c.Destination, time.Now())
	if err := notify.Prepare(&notice); err != nil {
		t.Fatal(err)
	}
	finish(t, ps, c, domain.DeliveryResult{
		State: domain.DeliveryFailed, Error: "HTTP 410", Gone: true, Announce: &notice,
	})
	d := stored(t, ps, p.UserID, gone.ID)
	if d.Enabled || d.DisabledReason != "HTTP 410" || d.Pending != 0 || d.Failed != 2 {
		t.Errorf("the channel %+v", d)
	}
	inboxPass(t, ps)
	order := drain(t, ps)
	if len(order["gone"]) != 0 || !slices.Equal(order["other"], []string{notice.Title}) {
		t.Errorf("sent %v", order)
	}

	// Switching it on forgets why it was off.
	on := true
	d2, err := ps.UpdateDestination(context.Background(), p.UserID, gone.ID, store.DestinationPatch{Enabled: &on})
	if err != nil || !d2.Enabled || d2.DisabledReason != "" || d2.Pending != 0 {
		t.Errorf("switched on %+v, %v", d2, err)
	}
}

func TestAnOldAddressSayingItIsGoneLeavesTheNewOneOn(t *testing.T) {
	ps, p := ordersFixture(t)
	a := channel(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "one")
	inboxPass(t, ps)
	c := claim(t, ps, time.Minute)
	settings, target := "sealed new", "new.example.com"
	if _, err := ps.UpdateDestination(context.Background(), p.UserID, a.ID,
		store.DestinationPatch{Settings: &settings, Target: &target}); err != nil {
		t.Fatal(err)
	}
	finish(t, ps, c[0], domain.DeliveryResult{State: domain.DeliveryFailed, Error: "HTTP 410", Gone: true})
	if d := stored(t, ps, p.UserID, a.ID); !d.Enabled || d.DisabledReason != "" {
		t.Errorf("the channel %+v", d)
	}
}

func TestSwitchingAChannelOffGivesUpWhatWaits(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	a := channel(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "one")
	raise(t, ps, p.UserID, "two")
	inboxPass(t, ps)
	held := claim(t, ps, time.Minute)
	off, on := false, true
	if _, err := ps.UpdateDestination(ctx, p.UserID, a.ID, store.DestinationPatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	// What was being sent is given up too: its sender records nothing.
	if finish(t, ps, held[0], delivered) {
		t.Error("recorded after the channel was switched off")
	}
	if _, err := ps.UpdateDestination(ctx, p.UserID, a.ID, store.DestinationPatch{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	if got := claim(t, ps, time.Minute); len(got) != 0 {
		t.Errorf("sent what had been given up: %v", titles(got))
	}
	for _, title := range []string{"one", "two"} {
		if got := deliveriesOf(t, ps, p.UserID, title)["a"]; got.State != domain.DeliveryFailed || got.LastError == "" {
			t.Errorf("%s: %+v", title, got)
		}
	}
}

// A test goes to the one channel it tests, whatever its filters, ahead of what
// waits, and is stored as read.
func TestATestIsForOneChannelAndGoesFirst(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	a := channel(t, ps, p.UserID, "a", func(d *domain.Destination) {
		d.MinSeverity, d.Topics = domain.SeverityCritical, []string{"position.*"}
	})
	channel(t, ps, p.UserID, "b")
	raise(t, ps, p.UserID, "waiting", severity(domain.SeverityCritical),
		func(n *domain.Notification) { n.Topic = "position.liquidated" })
	inboxPass(t, ps)

	n := notify.ChannelTest(a, "1", time.Now())
	if err := notify.Prepare(&n); err != nil {
		t.Fatal(err)
	}
	id, err := ps.RaiseTest(ctx, a.ID, n)
	if err != nil || id == "" {
		t.Fatalf("raised %q, %v", id, err)
	}
	if got, err := ps.GetNotification(ctx, p.UserID, id); got != nil || err != nil {
		t.Fatalf("listed before notifier numbered it: %+v, %v", got, err)
	}
	if pass := inboxPass(t, ps); pass.Queued != 1 {
		t.Errorf("pass %+v", pass)
	}
	got, err := ps.GetNotification(ctx, p.UserID, id)
	if err != nil || got == nil || got.ReadAt == nil || got.Topic != domain.TopicChannelTest {
		t.Fatalf("stored %+v, %v", got, err)
	}
	order := drain(t, ps)
	if !slices.Equal(order["a"], []string{n.Title, "waiting"}) || !slices.Equal(order["b"], []string{"waiting"}) {
		t.Errorf("sent %v", order)
	}
}

// Many notifiers claiming at once never send to one channel twice at a time.
func TestClaimsAtOnceTakeEachChannelOnce(t *testing.T) {
	ps, p := ordersFixture(t)
	for _, name := range []string{"a", "b", "c"} {
		channel(t, ps, p.UserID, name)
	}
	for _, title := range []string{"1", "2", "3"} {
		raise(t, ps, p.UserID, title)
	}
	inboxPass(t, ps)
	var mu sync.Mutex
	var all []domain.ClaimedDelivery
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got, err := ps.ClaimDeliveries(context.Background(), time.Minute, 2)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			all = append(all, got...)
		})
	}
	wg.Wait()
	seen := map[string]int{}
	for _, c := range all {
		seen[c.Destination.Name]++
	}
	if len(all) != 3 || seen["a"] != 1 || seen["b"] != 1 || seen["c"] != 1 {
		t.Errorf("claimed %v", titles(all))
	}
}

// A claim whose statement began before a delivery was given up does not take it
// back.
func TestAClaimDoesNotTakeBackWhatWasGivenUpMeanwhile(t *testing.T) {
	ps, p, db := ordersFixtureAt(t)
	ctx := context.Background()
	channel(t, ps, p.UserID, "a")
	raise(t, ps, p.UserID, "one")
	inboxPass(t, ps)

	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE notification_deliveries SET state = 'failed'`); err != nil {
		t.Fatal(err)
	}
	done := make(chan []domain.ClaimedDelivery, 1)
	go func() {
		got, err := ps.ClaimDeliveries(context.Background(), time.Minute, 10)
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()
	select {
	case got := <-done:
		t.Fatalf("the claim did not wait for the row: %v", titles(got))
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; len(got) != 0 {
		t.Errorf("claimed what was given up: %v", titles(got))
	}
}
