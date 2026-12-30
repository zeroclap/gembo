package main

// What the delivery of notifications must survive (issue #358), run against the
// real notifier as a process, a real database and a webhook on this machine. No
// test here runs Redis: the notifier needs none. They need PostgreSQL
// (GEMBO_TEST_DATABASE_URL).

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	"github.com/zeroclap/gembo/internal/pkg/webhook"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

const signingSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

// world is a database with one user, and what the tests put in it.
type world struct {
	t    *testing.T
	ps   *pgstore.Store
	db   *pgx.Conn
	user string
	box  *security.CredentialCipher
	env  map[string]string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	url := startuptest.Database(t)
	startuptest.SeedCredential(t, url, true)
	ps, err := pgstore.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ps.Close)
	db, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(ctx) })
	user, err := ps.GetUserByEmail(ctx, "startup@example.test")
	if err != nil || user == nil {
		t.Fatalf("the seeded user: %v, %v", user, err)
	}
	box, err := security.NewCredentialCipherFromBase64(startuptest.NotificationKey)
	if err != nil {
		t.Fatal(err)
	}
	// ci is held to the checks of production, and may call this machine. Redis is
	// named where nothing answers.
	env := startuptest.With(complete, map[string]string{
		"GEMBO_ENV": "ci", "DATABASE_URL": url, "REDIS_ADDR": "127.0.0.1:1",
	})
	return &world{t: t, ps: ps, db: db, user: user.ID, box: box, env: env}
}

func (w *world) start() *startuptest.Running {
	w.t.Helper()
	return startuptest.Run(w.t, w.env, ready)
}

// channel adds a webhook at url, as the API stores one.
func (w *world) channel(name, url string) string {
	w.t.Helper()
	plain, err := domain.WebhookSettings{URL: url, Secret: signingSecret}.Encode()
	if err != nil {
		w.t.Fatal(err)
	}
	sealed, err := w.box.Encrypt(plain)
	if err != nil {
		w.t.Fatal(err)
	}
	d := domain.Destination{
		UserID: w.user, Kind: domain.ChannelWebhook, Name: name, Target: name, Settings: sealed, Enabled: true,
		MinSeverity: domain.SeverityInfo,
	}
	if err := w.ps.CreateDestination(context.Background(), &d, 10); err != nil {
		w.t.Fatal(err)
	}
	return d.ID
}

// raise puts a critical notification in the user's inbox, as its cause would.
func (w *world) raise(title string) {
	w.t.Helper()
	n := domain.Notification{
		UserID: w.user, Topic: domain.TopicPositionLiquidated, Severity: domain.SeverityCritical,
		Title: title, Detail: "a venue's own words", DedupeKey: title,
	}
	if err := notify.Raise(context.Background(), w.ps, n); err != nil {
		w.t.Fatal(err)
	}
}

// delivery is how the push of the notification titled title to channel stands,
// or a zero one before it is queued.
func (w *world) delivery(title, channel string) domain.Delivery {
	w.t.Helper()
	var d domain.Delivery
	err := w.db.QueryRow(context.Background(), `SELECT x.state, x.attempts, x.last_error
		FROM notification_deliveries x JOIN notifications n ON n.id = x.notification_id
		WHERE n.title = $1 AND x.destination_id = $2`, title, channel).Scan(&d.State, &d.Attempts, &d.LastError)
	if err != nil && err != pgx.ErrNoRows {
		w.t.Fatal(err)
	}
	return d
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("waited 30 s for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// hook is a webhook on this machine.
type hook struct {
	t      *testing.T
	addr   string
	server *http.Server

	mu     sync.Mutex
	titles []string
	ids    []string
	faults []string
}

// listen starts a receiver at addr ("127.0.0.1:0" for any port) that answers
// each message as answer says.
func listen(t *testing.T, addr string, answer func(w http.ResponseWriter, r *http.Request)) *hook {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	h := &hook{t: t, addr: l.Addr().String()}
	h.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.record(r)
		answer(w, r)
	})}
	go func() { _ = h.server.Serve(l) }()
	t.Cleanup(func() { _ = h.server.Close() })
	return h
}

func ok(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func (h *hook) url() string { return "http://" + h.addr + "/hook/TOKEN-abcdefgh" }

// record checks a message as a receiver should, and keeps it.
func (h *hook) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m struct {
		ID   string `json:"id"`
		Data struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	fault := ""
	at := r.Header.Get("webhook-timestamp")
	var seconds int64
	if err := json.Unmarshal([]byte(at), &seconds); err != nil {
		fault = "timestamp " + at
	}
	want, err := webhook.Sign(signingSecret, r.Header.Get("webhook-id"), seconds, body)
	switch {
	case err != nil || r.Header.Get("webhook-signature") != want:
		fault = "the signature does not verify"
	case json.Unmarshal(body, &m) != nil || m.ID != r.Header.Get("webhook-id"):
		fault = "the body is not the message of its id: " + string(body)
	case strings.Contains(string(body), "venue's own words"):
		fault = "the body holds the detail: " + string(body)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if fault != "" {
		h.faults = append(h.faults, fault)
	}
	h.titles, h.ids = append(h.titles, m.Data.Title), append(h.ids, m.ID)
}

// got is the titles received, and fails the test on a message that was wrong.
func (h *hook) got() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.faults) > 0 {
		h.t.Fatalf("received: %v", h.faults)
	}
	return slices.Clone(h.titles)
}

func TestACriticalNotificationArrivesWithinSeconds(t *testing.T) {
	w := newWorld(t)
	r := listen(t, "127.0.0.1:0", ok)
	channel := w.channel("pager", r.url())
	notifier := w.start()

	raised := time.Now()
	w.raise("liquidated")
	eventually(t, "the message", func() bool { return len(r.got()) == 1 })
	if took := time.Since(raised); took > 5*time.Second {
		t.Errorf("it took %s", took)
	}
	eventually(t, "the record", func() bool { return w.delivery("liquidated", channel).State == domain.DeliveryDelivered })
	notifier.Stop(t)
	if out := notifier.Output(); strings.Contains(out, "TOKEN-abcdefgh") || strings.Contains(out, signingSecret) {
		t.Errorf("the log holds a secret:\n%s", out)
	}
}

func TestAReceiverThatWasDownLosesNothing(t *testing.T) {
	w := newWorld(t)
	down := listen(t, "127.0.0.1:0", ok)
	channel := w.channel("pager", down.url())
	_ = down.server.Close()
	notifier := w.start()

	w.raise("first")
	w.raise("second")
	eventually(t, "a failed attempt", func() bool { return w.delivery("first", channel).Attempts > 0 })
	if d := w.delivery("first", channel); d.State == domain.DeliveryDelivered || d.State == domain.DeliveryFailed {
		t.Fatalf("given up: %+v", d)
	}
	r := listen(t, down.addr, ok)
	eventually(t, "both messages", func() bool { return len(r.got()) == 2 })
	if got := r.got(); !slices.Equal(got, []string{"first", "second"}) {
		t.Errorf("received %v", got)
	}
	eventually(t, "the records", func() bool { return w.delivery("second", channel).State == domain.DeliveryDelivered })
	if out := notifier.Output(); strings.Contains(out, "TOKEN-abcdefgh") {
		t.Errorf("the log holds the address:\n%s", out)
	}
}

// A notifier killed while it sends does not know whether the receiver took the
// message, so the next one sends it again.
func TestAKilledNotifierLosesNothing(t *testing.T) {
	w := newWorld(t)
	release := make(chan struct{})
	var once sync.Once
	r := listen(t, "127.0.0.1:0", func(rw http.ResponseWriter, req *http.Request) {
		first := false
		once.Do(func() { first = true })
		if first {
			<-release
		}
		ok(rw, req)
	})
	defer close(release)
	channel := w.channel("pager", r.url())
	notifier := w.start()

	w.raise("liquidated")
	eventually(t, "the send", func() bool { return len(r.got()) == 1 })
	notifier.Kill()
	if d := w.delivery("liquidated", channel); d.State != domain.DeliverySending {
		t.Fatalf("after the kill: %+v", d)
	}
	// The claim of the dead one runs out: here at once, not after its 30 s.
	if _, err := w.db.Exec(context.Background(), `UPDATE notification_deliveries SET claimed_until = NOW()`); err != nil {
		t.Fatal(err)
	}
	w.start()
	eventually(t, "the message again", func() bool {
		return w.delivery("liquidated", channel).State == domain.DeliveryDelivered
	})
	if d := w.delivery("liquidated", channel); d.Attempts != 2 || len(r.got()) != 2 {
		t.Errorf("delivery %+v, received %v", d, r.got())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids[0] != r.ids[1] {
		t.Errorf("the two have different ids: %v", r.ids)
	}
}

func TestAGoneReceiverIsSwitchedOffAndTheUserToldElsewhere(t *testing.T) {
	w := newWorld(t)
	gone := listen(t, "127.0.0.1:0", func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusGone) })
	other := listen(t, "127.0.0.1:0", ok)
	channel := w.channel("gone", gone.url())
	w.channel("other", other.url())
	w.start()

	w.raise("liquidated")
	eventually(t, "both messages", func() bool { return len(other.got()) == 2 })
	if got := other.got(); !slices.Equal(got, []string{"liquidated", "Channel switched off: gone"}) {
		t.Errorf("the other received %v", got)
	}
	d, err := w.ps.GetDestination(context.Background(), w.user, channel)
	if err != nil || d.Enabled || !strings.Contains(d.DisabledReason, "410") {
		t.Errorf("the channel %+v, %v", d, err)
	}
	w.raise("again")
	eventually(t, "the next one", func() bool { return len(other.got()) == 3 })
	if got := gone.got(); len(got) != 1 {
		t.Errorf("sent on to the gone receiver: %v", got)
	}
}

func TestAnInternalAddressIsNeverCalled(t *testing.T) {
	w := newWorld(t)
	r := listen(t, "127.0.0.1:0", ok)
	_, port, err := net.SplitHostPort(r.addr)
	if err != nil {
		t.Fatal(err)
	}
	// Stored past the API, which refuses the first two itself: what the notifier
	// refuses on its own. The third passes the API and is found out when it is
	// resolved.
	channels := []string{
		w.channel("metadata", "https://169.254.169.254/latest"),
		w.channel("private", "https://10.255.255.1/hook"),
		w.channel("name", "https://localhost.:"+port+"/hook"),
	}
	w.start()

	w.raise("liquidated")
	for _, channel := range channels {
		eventually(t, "a refusal", func() bool { return w.delivery("liquidated", channel).State == domain.DeliveryFailed })
		if d := w.delivery("liquidated", channel); d.Attempts != 1 || !strings.Contains(d.LastError, "not a public address") {
			t.Errorf("delivery %+v", d)
		}
	}
	if got := r.got(); len(got) != 0 {
		t.Errorf("reached: %v", got)
	}
}
