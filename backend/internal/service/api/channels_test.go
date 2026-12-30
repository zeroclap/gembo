package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/security"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	"github.com/zeroclap/gembo/internal/pkg/webhook"
	"github.com/zeroclap/gembo/internal/store"
)

func (f *fakeInbox) ListDestinations(_ context.Context, userID string) ([]domain.Destination, error) {
	f.asked = userID
	out := []domain.Destination{}
	for _, d := range f.destinations {
		if d.UserID == userID {
			out = append(out, d)
		}
	}
	return out, f.err
}

func (f *fakeInbox) GetDestination(_ context.Context, userID, id string) (*domain.Destination, error) {
	f.asked = userID
	for _, d := range f.destinations {
		if d.UserID == userID && d.ID == id {
			return &d, f.err
		}
	}
	return nil, f.err
}

func (f *fakeInbox) CreateDestination(_ context.Context, d *domain.Destination, max int) error {
	if len(f.destinations) >= max {
		return store.ErrTooManyDestinations
	}
	d.ID = "33333333-3333-3333-3333-" + strconv.Itoa(100000000000+len(f.destinations))
	f.destinations = append(f.destinations, *d)
	return f.err
}

func (f *fakeInbox) UpdateDestination(_ context.Context, userID, id string, p store.DestinationPatch) (*domain.Destination, error) {
	f.patches = append(f.patches, p)
	i := slices.IndexFunc(f.destinations, func(d domain.Destination) bool { return d.UserID == userID && d.ID == id })
	if i < 0 {
		return nil, f.err
	}
	d := &f.destinations[i]
	if p.Name != nil {
		d.Name = *p.Name
	}
	if p.Enabled != nil {
		d.Enabled = *p.Enabled
	}
	if p.MinSeverity != nil {
		d.MinSeverity = *p.MinSeverity
	}
	if p.Topics != nil {
		d.Topics = *p.Topics
	}
	if p.Minimal != nil {
		d.Minimal = *p.Minimal
	}
	if p.Settings != nil {
		d.Settings, d.Target = *p.Settings, *p.Target
	}
	out := *d
	return &out, f.err
}

func (f *fakeInbox) DeleteDestination(_ context.Context, userID, id string) (bool, error) {
	n := len(f.destinations)
	f.destinations = slices.DeleteFunc(f.destinations, func(d domain.Destination) bool { return d.UserID == userID && d.ID == id })
	return len(f.destinations) < n, f.err
}

func (f *fakeInbox) RaiseTest(_ context.Context, destinationID string, n domain.Notification) (string, error) {
	f.tests = append(f.tests, n)
	return mineID, f.err
}

func (f *fakeInbox) ListDeliveries(_ context.Context, userID, _ string) ([]domain.Delivery, error) {
	f.asked = userID
	return f.deliveries, f.err
}

const hookURL = "https://hooks.example.com/services/T000/abcdefgh1234"

func channelBox(t *testing.T) *security.CredentialCipher {
	t.Helper()
	box, err := security.NewCredentialCipherFromBase64(startuptest.NotificationKey)
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func newChannelHandler(t *testing.T) (*Handler, *fakeInbox, *security.CredentialCipher) {
	t.Helper()
	f := newFakeInbox()
	h := newInboxHandler(f)
	box := channelBox(t)
	WithChannels(box, webhook.Policy{})(h)
	return h, f, box
}

// held is what a destination's encrypted settings say.
func held(t *testing.T, box *security.CredentialCipher, settings string) domain.WebhookSettings {
	t.Helper()
	plain, err := box.Decrypt(settings)
	if err != nil {
		t.Fatal(err)
	}
	var out domain.WebhookSettings
	if err := json.Unmarshal([]byte(plain), &out); err != nil {
		t.Fatalf("%q: %v", plain, err)
	}
	return out
}

func addChannel(t *testing.T, h *Handler, body string) destinationReply {
	t.Helper()
	return data[destinationReply](t, callInbox(h, "POST", "/v1/notification-destinations", body))
}

// A webhook's address and signing secret are stored encrypted. The secret is
// served once, and the address never again.
func TestAWebhookIsStoredEncryptedAndShownOnlyByHint(t *testing.T) {
	h, f, box := newChannelHandler(t)
	rec := callInbox(h, "POST", "/v1/notification-destinations",
		`{"name":" pager ","url":"`+hookURL+`","min_severity":"warning","topics":["position.*","position.*"],"minimal":true}`)
	got := data[destinationReply](t, rec)
	if got.Name != "pager" || got.Kind != domain.ChannelWebhook || !got.Enabled || got.MinSeverity != domain.SeverityWarning ||
		!got.Minimal || !slices.Equal(got.Topics, []string{"position.*"}) || got.Target != "hooks.example.com/…1234" {
		t.Errorf("added %+v", got)
	}
	if !strings.HasPrefix(got.Secret, "whsec_") {
		t.Errorf("secret %q", got.Secret)
	}
	if body := rec.Body.String(); strings.Contains(body, "services/T000") || strings.Contains(body, "user_id") {
		t.Errorf("the reply holds what it must not: %s", body)
	}
	stored := f.destinations[0]
	if stored.UserID != "test-user-id" || strings.Contains(stored.Settings, "hooks.example.com") {
		t.Errorf("stored %+v", stored)
	}
	if s := held(t, box, stored.Settings); s.URL != hookURL || s.Secret != got.Secret {
		t.Errorf("settings %+v", s)
	}

	rec = callInbox(h, "GET", "/v1/notification-destinations", "")
	if list := data[[]domain.Destination](t, rec); len(list) != 1 || f.asked != "test-user-id" {
		t.Errorf("listed %+v", list)
	}
	for _, secret := range []string{got.Secret, "services/T000", stored.Settings} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("the list holds %q: %s", secret, rec.Body)
		}
	}

	// Everything, of every severity, unless the request says otherwise.
	if d := addChannel(t, h, `{"name":"all","url":"`+hookURL+`"}`); d.MinSeverity != domain.SeverityInfo ||
		len(d.Topics) != 0 || d.Minimal || d.Secret == got.Secret {
		t.Errorf("the defaults %+v", d)
	}
}

func TestChannelsThatAreRefused(t *testing.T) {
	h, f, _ := newChannelHandler(t)
	ok := `"name":"a","url":"` + hookURL + `"`
	for body, want := range map[string]string{
		`x`:                              "invalid_body",
		`{"url":"` + hookURL + `"}`:      "invalid_destination",
		`{` + ok + `,"kind":"telegram"}`: "invalid_destination",
		`{"name":"a\u0007","url":"` + hookURL + `"}`:                         "invalid_destination",
		`{"name":"` + strings.Repeat("x", 65) + `","url":"` + hookURL + `"}`: "invalid_destination",
		`{` + ok + `,"min_severity":"loud"}`:                                 "invalid_destination",
		`{` + ok + `,"topics":["nothing.*"]}`:                                "invalid_destination",
		`{"name":"a"}`:                                                       "invalid_destination",
		`{"name":"a","url":"http://hooks.example.com/x"}`:                    "invalid_destination",
		`{"name":"a","url":"https://10.0.0.5/x"}`:                            "invalid_destination",
		`{"name":"a","url":"https://169.254.169.254/latest"}`:                "invalid_destination",
		`{"name":"a","url":"https://localhost/x"}`:                           "invalid_destination",
		`{"name":"a","url":"https://user:pw@example.com/x"}`:                 "invalid_destination",
	} {
		rec := callInbox(h, "POST", "/v1/notification-destinations", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"`+want+`"`) {
			t.Errorf("%s: %d %s, want %s", body, rec.Code, rec.Body, want)
		}
		if strings.Contains(rec.Body.String(), ":pw@") {
			t.Errorf("a refusal repeats the address: %s", rec.Body)
		}
	}
	if len(f.destinations) != 0 {
		t.Fatalf("stored %+v", f.destinations)
	}

	for range maxDestinations {
		addChannel(t, h, `{`+ok+`}`)
	}
	rec := callInbox(h, "POST", "/v1/notification-destinations", `{`+ok+`}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "too_many_destinations") {
		t.Errorf("one too many: %d %s", rec.Code, rec.Body)
	}
}

func TestChangingAChannel(t *testing.T) {
	h, f, box := newChannelHandler(t)
	added := addChannel(t, h, `{"name":"a","url":"`+hookURL+`"}`)
	path := "/v1/notification-destinations/" + added.ID
	update := func(body string) destinationReply {
		t.Helper()
		return data[destinationReply](t, callInbox(h, "PUT", path, body))
	}

	// What is not given is kept, the address included.
	got := update(`{"enabled":false}`)
	if got.Enabled || got.Secret != "" || got.Name != "a" {
		t.Errorf("disabled %+v", got)
	}
	if p := f.patches[len(f.patches)-1]; p.Settings != nil || p.Name != nil || p.Topics != nil || p.MinSeverity != nil || p.Minimal != nil {
		t.Errorf("patch %+v", p)
	}
	update(`{"topics":[],"min_severity":"critical","minimal":true,"name":"b"}`)
	if p := f.patches[len(f.patches)-1]; p.Topics == nil || len(*p.Topics) != 0 || *p.MinSeverity != domain.SeverityCritical ||
		!*p.Minimal || *p.Name != "b" {
		t.Errorf("patch %+v", p)
	}

	// A new address keeps the secret, and a new secret keeps the address.
	other := "https://other.example.com/hook/zyxwvutsrqp"
	got = update(`{"url":"` + other + `"}`)
	if s := held(t, box, f.destinations[0].Settings); s.URL != other || s.Secret != added.Secret || got.Secret != "" ||
		got.Target != "other.example.com/…srqp" {
		t.Errorf("new address: %+v, reply %+v", s, got)
	}
	got = update(`{"rotate_secret":true}`)
	if s := held(t, box, f.destinations[0].Settings); s.URL != other || s.Secret != got.Secret || got.Secret == added.Secret {
		t.Errorf("new secret: %+v, reply %q", s, got.Secret)
	}

	n := len(f.patches)
	for _, body := range []string{`{"name":" "}`, `{"min_severity":"loud"}`, `{"topics":["a.*"]}`, `{"url":"https://127.0.0.1/x"}`, `x`} {
		if rec := callInbox(h, "PUT", path, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(f.patches) != n {
		t.Errorf("a refused change was stored: %+v", f.patches[n:])
	}

	// Settings that cannot be read are replaced only whole.
	f.destinations[0].Settings = "enc:v1:bm90IGEgY2lwaGVydGV4dCBhdCBhbGw="
	if !box.IsEncrypted(f.destinations[0].Settings) {
		t.Fatal("the test's ciphertext is not taken for one")
	}
	for _, body := range []string{`{"url":"` + other + `"}`, `{"rotate_secret":true}`} {
		if rec := callInbox(h, "PUT", path, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	got = update(`{"url":"` + other + `","rotate_secret":true}`)
	if s := held(t, box, f.destinations[0].Settings); s.URL != other || s.Secret != got.Secret {
		t.Errorf("replaced: %+v", s)
	}
}

func TestAChannelOfAnotherUserIsNotThere(t *testing.T) {
	h, f, _ := newChannelHandler(t)
	f.destinations = []domain.Destination{{ID: theirsID, UserID: "other", Name: "theirs", Enabled: true}}
	for _, id := range []string{theirsID, mineID, "not-an-id"} {
		for _, call := range [][2]string{{"PUT", ""}, {"DELETE", ""}, {"POST", "/test"}} {
			rec := callInbox(h, call[0], "/v1/notification-destinations/"+id+call[1], `{"name":"mine now"}`)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s%s: %d %s", call[0], id, call[1], rec.Code, rec.Body)
			}
		}
	}
	if list := data[[]domain.Destination](t, callInbox(h, "GET", "/v1/notification-destinations", "")); len(list) != 0 {
		t.Errorf("listed %+v", list)
	}
	if len(f.destinations) != 1 || f.destinations[0].Name != "theirs" || len(f.tests) != 0 {
		t.Errorf("touched: %+v, %+v", f.destinations, f.tests)
	}
}

func TestTestingAndRemovingAChannel(t *testing.T) {
	h, f, _ := newChannelHandler(t)
	added := addChannel(t, h, `{"name":"pager","url":"`+hookURL+`"}`)
	path := "/v1/notification-destinations/" + added.ID

	got := data[testReply](t, callInbox(h, "POST", path+"/test", ""))
	if got.NotificationID != mineID || len(f.tests) != 1 {
		t.Fatalf("tested %+v, raised %+v", got, f.tests)
	}
	n := f.tests[0]
	if n.Topic != domain.TopicChannelTest || n.UserID != "test-user-id" || n.DedupeKey == "" || !strings.Contains(n.Title, "pager") {
		t.Errorf("raised %+v", n)
	}
	// Every test is news.
	callInbox(h, "POST", path+"/test", "")
	if len(f.tests) != 2 || f.tests[1].DedupeKey == n.DedupeKey {
		t.Errorf("a second test: %+v", f.tests)
	}

	data[destinationReply](t, callInbox(h, "PUT", path, `{"enabled":false}`))
	rec := callInbox(h, "POST", path+"/test", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "destination_disabled") || len(f.tests) != 2 {
		t.Errorf("a test of a channel that is off: %d %s", rec.Code, rec.Body)
	}

	removed := data[destinationReply](t, callInbox(h, "DELETE", path, ""))
	if removed.ID != added.ID || len(f.destinations) != 0 {
		t.Errorf("removed %+v, left %+v", removed, f.destinations)
	}
	if rec := callInbox(h, "DELETE", path, ""); rec.Code != http.StatusNotFound {
		t.Errorf("removed twice: %d", rec.Code)
	}
}

func TestChannelRoutesNeedASignInAStoreAndTheKey(t *testing.T) {
	routes := [][2]string{
		{"GET", ""}, {"POST", ""}, {"PUT", "/" + mineID}, {"DELETE", "/" + mineID}, {"POST", "/" + mineID + "/test"},
	}
	h, _, _ := newChannelHandler(t)
	for _, r := range routes {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(r[0], "/v1/notification-destinations"+r[1], nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%v with no token: %d", r, rec.Code)
		}
		rec = callInbox(newInboxHandler(newFakeInbox()), r[0], "/v1/notification-destinations"+r[1], `{}`)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "channels_unavailable") {
			t.Errorf("%v with no key: %d %s", r, rec.Code, rec.Body)
		}
		rec = callInbox(newInboxHandler(nil), r[0], "/v1/notification-destinations"+r[1], `{}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%v with no store: %d", r, rec.Code)
		}
	}
}

func TestANotificationIsShownWithWhereItWasPushed(t *testing.T) {
	f := newFakeInbox()
	f.deliveries = []domain.Delivery{{ID: "d1", Destination: "pager", State: domain.DeliveryFailed, LastError: "HTTP 500"}}
	h := newInboxHandler(f)
	n := data[domain.Notification](t, callInbox(h, "GET", "/v1/notifications/"+mineID, ""))
	if len(n.Deliveries) != 1 || n.Deliveries[0].Destination != "pager" || n.Deliveries[0].LastError != "HTTP 500" {
		t.Errorf("shown %+v", n)
	}
}
