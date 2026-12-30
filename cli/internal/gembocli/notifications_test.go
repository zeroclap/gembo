package gembocli

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	notificationID = "11111111-1111-1111-1111-111111111111"
	listRoute      = "GET /v1/notifications"
)

func inboxOf(seen time.Duration, titles ...string) NotificationList {
	at := apiNow.Add(-seen)
	list := NotificationList{Notifications: []Notification{}, Unread: len(titles), NotifierSeenAt: &at}
	for i, title := range titles {
		list.Notifications = append(list.Notifications, Notification{ID: notificationID, Number: int64(len(titles) - i),
			Severity: SeverityCritical, Title: title, OccurredAt: apiNow.Add(-time.Hour)})
	}
	return list
}

func TestNotificationsListShowsTheInbox(t *testing.T) {
	f := newFakeAPI(t)
	f.onData(listRoute, http.StatusOK, inboxOf(time.Second, "Liquidated: BTC\x1b[2J", "Opened: ETH"))
	r := f.run("", "notifications", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "NUMBER", "critical", "Liquidated: BTC", "Opened: ETH", notificationID, "2 unread.")
	// What the API serves is printed with nothing a terminal would act on.
	mustNotContain(t, "stdout", r.stdout, "\x1b", "Older ones")
	if got := f.asked()[0].Path; got != "/v1/notifications?limit=20" {
		t.Errorf("asked %s", got)
	}

	f = newFakeAPI(t)
	f.on(listRoute, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"notifications":[],"unread":0,"notifier_seen_at":"2020-03-01T10:00:00Z"},"ts":"2020-03-01T10:00:00Z","next":"41"}`))
	})
	r = f.run("", "notifications", "list", "-unread", "-severity", "warning", "-limit", "5", "-before", "90")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "No notifications.", "0 unread.",
		"notifications list -unread -severity warning -before 41")
	if got := f.asked()[0].Path; got != "/v1/notifications?before=90&limit=5&severity=warning&unread=true" {
		t.Errorf("asked %s", got)
	}
}

func TestNotificationsListSaysWhenTheNotifierIsBehind(t *testing.T) {
	for want, list := range map[string]NotificationList{
		"notifier was last seen": inboxOf(10*time.Minute, "Opened: ETH"),
		"notifier has never run": {Notifications: []Notification{}},
	} {
		f := newFakeAPI(t)
		f.onData(listRoute, http.StatusOK, list)
		r := f.run("", "notifications", "list")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, want)
	}
}

func TestNotificationsShow(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/notifications/{id}", http.StatusOK, map[string]any{
		"id": notificationID, "number": 3, "topic": "position.close_failed", "severity": "critical",
		"title": "Close failed: BTC", "body": "The position is still held.", "detail": "bybit: \x1b]0;gone",
		"position_id": "pos-1", "venue": "bybit", "data": map[string]string{"leg": "long"},
		"occurred_at": apiNow, "read_at": nil,
	})
	r := f.run("", "notifications", "show", notificationID)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Close failed: BTC", "The position is still held.", "position.close_failed",
		`{"leg":"long"}`, "bybit: ", "positions show pos-1", "read")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
}

func TestNotificationsRead(t *testing.T) {
	for _, tt := range []struct {
		args []string
		body string
	}{
		{[]string{"notifications", "read", "a", "b"}, `{"ids":["a","b"]}`},
		{[]string{"notifications", "read", "-all"}, `{"all":true}`},
	} {
		f := newFakeAPI(t)
		f.onData("POST /v1/notifications/read", http.StatusOK, NotificationsRead{Marked: 2})
		r := f.run("", tt.args...)
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "Marked 2 read.")
		if got := f.asked()[0].Body; got != tt.body {
			t.Errorf("%v sent %s, want %s", tt.args, got, tt.body)
		}
	}
	f := newFakeAPI(t)
	f.on("POST /v1/notifications/read", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "notification not found: nothing was marked")
	})
	r := f.run("", "notifications", "read", "a")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "nothing was marked")
}

func TestNotificationsUsage(t *testing.T) {
	for _, args := range []string{
		"", "bogus", "list extra", "list -severity loud", "list -limit 0", "list -limit 501", "list -before 0",
		"show", "show a b", "read", "read -all a",
	} {
		f := newFakeAPI(t)
		r := f.run("", append([]string{"notifications"}, strings.Fields(args)...)...)
		wantCode(t, r, 2)
		if len(f.asked()) != 0 {
			t.Errorf("%q sent %+v", args, f.asked())
		}
	}
}
