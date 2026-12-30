package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	mineID   = "11111111-1111-1111-1111-111111111111"
	theirsID = "22222222-2222-2222-2222-222222222222"
)

// fakeInbox is a store.NotificationStore that holds one notification of the test
// user and one of another, and records what it was asked.
type fakeInbox struct {
	items map[string][]domain.Notification // by user
	query store.NotificationQuery
	asked string // the user of the last call
	next  int64
	seen  time.Time
	err   error

	// What channels_test.go looks at.
	destinations []domain.Destination
	patches      []store.DestinationPatch
	tests        []domain.Notification
	deliveries   []domain.Delivery
}

func newFakeInbox() *fakeInbox {
	return &fakeInbox{items: map[string][]domain.Notification{
		"test-user-id": {{ID: mineID, UserID: "test-user-id", Number: 7, Title: "mine", Severity: domain.SeverityInfo}},
		"other":        {{ID: theirsID, UserID: "other", Number: 8, Title: "theirs"}},
	}}
}

func (f *fakeInbox) RaiseNotifications(context.Context, ...domain.Notification) error { return nil }

func (f *fakeInbox) ListNotifications(_ context.Context, userID string, q store.NotificationQuery) (store.NotificationPage, error) {
	f.asked, f.query = userID, q
	return store.NotificationPage{Notifications: f.items[userID], Next: f.next, Unread: len(f.items[userID])}, f.err
}

func (f *fakeInbox) GetNotification(_ context.Context, userID, id string) (*domain.Notification, error) {
	f.asked = userID
	for _, n := range f.items[userID] {
		if n.ID == id {
			return &n, f.err
		}
	}
	return nil, f.err
}

func (f *fakeInbox) MarkNotificationsRead(_ context.Context, userID string, ids []string) (int, error) {
	f.asked = userID
	for _, id := range ids {
		if n, _ := f.GetNotification(context.Background(), userID, id); n == nil {
			return 0, store.ErrNotificationNotFound
		}
	}
	return len(ids), f.err
}

func (f *fakeInbox) MarkAllNotificationsRead(_ context.Context, userID string) (int, error) {
	f.asked = userID
	return len(f.items[userID]), f.err
}

func (f *fakeInbox) NotifierStatus(context.Context) (domain.NotifierStatus, error) {
	return domain.NotifierStatus{SeenAt: f.seen}, nil
}

func callInbox(h *Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest(method, path, strings.NewReader(body)))
	return rec
}

func newInboxHandler(f *fakeInbox) *Handler {
	h := newTestHandler(nil, nil)
	if f != nil {
		h.notifications = f
	}
	return h
}

func TestNotificationsAreListedForTheSignedInUser(t *testing.T) {
	f := newFakeInbox()
	h := newInboxHandler(f)
	f.next = 7

	rec := callInbox(h, "GET", "/v1/notifications", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var reply struct {
		Data notificationList `json:"data"`
		Next string           `json:"next"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if f.asked != "test-user-id" || len(reply.Data.Notifications) != 1 || reply.Data.Notifications[0].Title != "mine" ||
		reply.Data.Unread != 1 || reply.Data.NotifierSeenAt != nil || reply.Next != "7" {
		t.Errorf("asked for %s, got %+v, next %q", f.asked, reply.Data, reply.Next)
	}
	if strings.Contains(rec.Body.String(), "user_id") {
		t.Errorf("the reply names the user: %s", rec.Body)
	}
	if f.query.Limit != defaultNotificationPage || f.query.After != nil || f.query.Unread || f.query.Severity != "" {
		t.Errorf("query %+v", f.query)
	}

	f.seen = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	got := data[notificationList](t, callInbox(h, "GET", "/v1/notifications?after=0&unread=true&severity=warning&limit=2", ""))
	if got.NotifierSeenAt == nil || !got.NotifierSeenAt.Equal(f.seen) {
		t.Errorf("seen %v", got.NotifierSeenAt)
	}
	if q := f.query; q.After == nil || *q.After != 0 || !q.Unread || q.Severity != domain.SeverityWarning || q.Limit != 2 {
		t.Errorf("query %+v", q)
	}
	callInbox(h, "GET", "/v1/notifications?before=9", "")
	if f.query.Before != 9 || f.query.After != nil {
		t.Errorf("query %+v", f.query)
	}
}

func TestNotificationRequestsThatAreRefused(t *testing.T) {
	h := newInboxHandler(newFakeInbox())
	tests := []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/v1/notifications?after=-1", "", 400},
		{"GET", "/v1/notifications?after=x", "", 400},
		{"GET", "/v1/notifications?after=1&before=5", "", 400},
		{"GET", "/v1/notifications?before=0", "", 400},
		{"GET", "/v1/notifications?limit=0", "", 400},
		{"GET", "/v1/notifications?limit=501", "", 400},
		{"GET", "/v1/notifications?unread=maybe", "", 400},
		{"GET", "/v1/notifications?severity=loud", "", 400},
		{"GET", "/v1/notifications/not-an-id", "", 404},
		{"GET", "/v1/notifications/" + theirsID, "", 404},
		{"POST", "/v1/notifications/read", `{}`, 400},
		{"POST", "/v1/notifications/read", `{"all":true,"ids":["` + mineID + `"]}`, 400},
		{"POST", "/v1/notifications/read", `x`, 400},
		{"POST", "/v1/notifications/read", `{"ids":["nope"]}`, 404},
		{"POST", "/v1/notifications/read", `{"ids":["` + mineID + `","` + theirsID + `"]}`, 404},
	}
	for _, tt := range tests {
		if rec := callInbox(h, tt.method, tt.path, tt.body); rec.Code != tt.status {
			t.Errorf("%s %s %s: %d, want %d: %s", tt.method, tt.path, tt.body, rec.Code, tt.status, rec.Body)
		}
	}
}

func TestReadingAndShowingNotifications(t *testing.T) {
	f := newFakeInbox()
	h := newInboxHandler(f)
	if n := data[domain.Notification](t, callInbox(h, "GET", "/v1/notifications/"+mineID, "")); n.Title != "mine" || n.Number != 7 {
		t.Errorf("shown %+v", n)
	}
	for body, want := range map[string]int{`{"ids":["` + mineID + `"]}`: 1, `{"all":true}`: 1} {
		f.asked = ""
		got := data[notificationsRead](t, callInbox(h, "POST", "/v1/notifications/read", body))
		if got.Marked != want || f.asked != "test-user-id" {
			t.Errorf("%s: marked %d for %q", body, got.Marked, f.asked)
		}
	}
}

func TestNotificationsNeedASignInAndAStore(t *testing.T) {
	h := newInboxHandler(newFakeInbox())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/notifications", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	for _, path := range []string{"/v1/notifications", "/v1/notifications/" + mineID} {
		if rec := callInbox(newInboxHandler(nil), "GET", path, ""); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with no store: %d", path, rec.Code)
		}
	}
	f := newFakeInbox()
	f.err = errors.New("database: password secret")
	rec = callInbox(newInboxHandler(f), "GET", "/v1/notifications", "")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("a failed read: %d %s", rec.Code, rec.Body)
	}
}
