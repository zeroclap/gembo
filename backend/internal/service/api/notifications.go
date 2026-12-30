package api

// Each user's inbox of notifications (issue #356, design in #350). notifier
// fills it; these routes read it and mark it read, and every one of them is of
// the signed-in user alone.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// defaultNotificationPage and maxNotificationPage are how many a page holds
	// when a request does not say, and the most it may ask for.
	defaultNotificationPage = 50
	maxNotificationPage     = 500
	// maxReadIDs is the most notifications one request may name.
	maxReadIDs = 500
)

// WithNotificationStore sets the store behind the notification routes.
func WithNotificationStore(ns store.NotificationStore) HandlerOption {
	return func(h *Handler) { h.notifications = ns }
}

// notificationList is a page of the inbox. NotifierSeenAt is null until notifier
// has run: while it is down the inbox does not move, and a client says so.
type notificationList struct {
	Notifications  []domain.Notification `json:"notifications"`
	Unread         int                   `json:"unread"`
	NotifierSeenAt *time.Time            `json:"notifier_seen_at"`
}

type readNotificationsRequest struct {
	IDs []string `json:"ids"`
	All bool     `json:"all"`
}

// notificationsRead is how many notifications a request marked read.
type notificationsRead struct {
	Marked int `json:"marked"`
}

func (h *Handler) requireNotificationStore(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	if h.notifications == nil {
		writeErr(w, http.StatusServiceUnavailable, "notifications_unavailable", "notifications require a configured database")
		return authUser{}, false
	}
	return h.currentAuthUser(w, r)
}

// handleListNotifications lists the user's inbox, newest first, or, with after,
// the oldest of those numbered higher, in order. The envelope's next is the
// after, or the before, of the page that follows.
func (h *Handler) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireNotificationStore(w, r)
	if !ok {
		return
	}
	q, err := notificationQuery(r.URL.Query())
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	page, err := h.notifications.ListNotifications(r.Context(), au.ID, q)
	if err != nil {
		slog.Error("list notifications", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to list the notifications")
		return
	}
	list := notificationList{Notifications: page.Notifications, Unread: page.Unread}
	status, err := h.notifications.NotifierStatus(r.Context())
	if err != nil {
		slog.Warn("read notifier status", "error", err)
	} else if !status.SeenAt.IsZero() {
		list.NotifierSeenAt = &status.SeenAt
	}
	next := ""
	if page.Next > 0 {
		next = strconv.FormatInt(page.Next, 10)
	}
	writePage(w, list, next)
}

// notificationQuery reads after, before, unread, severity and limit.
func notificationQuery(values url.Values) (store.NotificationQuery, error) {
	q := store.NotificationQuery{Limit: defaultNotificationPage}
	number := func(name string, lowest int64) (int64, error) {
		n, err := strconv.ParseInt(values.Get(name), 10, 64)
		if err != nil || n < lowest {
			return 0, fmt.Errorf("%s must be a whole number from %d", name, lowest)
		}
		return n, nil
	}
	if values.Has("after") {
		if values.Has("before") {
			return q, errors.New("after and before cannot be used together")
		}
		after, err := number("after", 0)
		if err != nil {
			return q, err
		}
		q.After = &after
	}
	if values.Has("before") {
		before, err := number("before", 1)
		if err != nil {
			return q, err
		}
		q.Before = before
	}
	if values.Has("limit") {
		limit, err := number("limit", 1)
		if err != nil || limit > maxNotificationPage {
			return q, fmt.Errorf("limit must be a whole number from 1 to %d", maxNotificationPage)
		}
		q.Limit = int(limit)
	}
	if values.Has("unread") {
		unread, err := strconv.ParseBool(values.Get("unread"))
		if err != nil {
			return q, errors.New("unread must be true or false")
		}
		q.Unread = unread
	}
	if values.Has("severity") {
		q.Severity = domain.Severity(values.Get("severity"))
		if !q.Severity.Valid() {
			return q, fmt.Errorf("severity must be %s, %s or %s",
				domain.SeverityCritical, domain.SeverityWarning, domain.SeverityInfo)
		}
	}
	return q, nil
}

// handleGetNotification returns one notification of the user's, with where it
// was pushed.
func (h *Handler) handleGetNotification(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireNotificationStore(w, r)
	if !ok {
		return
	}
	notFound := func() { writeErr(w, http.StatusNotFound, "not_found", "notification not found") }
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		notFound()
		return
	}
	n, err := h.notifications.GetNotification(r.Context(), au.ID, id)
	if err == nil && n != nil {
		n.Deliveries, err = h.notifications.ListDeliveries(r.Context(), au.ID, n.ID)
	}
	switch {
	case err != nil:
		slog.Error("get notification", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to read the notification")
	case n == nil:
		notFound()
	default:
		writeOK(w, n)
	}
}

// handleReadNotifications marks the named notifications read, or all of them.
// It marks none when one of the named ones is not the user's.
func (h *Handler) handleReadNotifications(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireNotificationStore(w, r)
	if !ok {
		return
	}
	var req readNotificationsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	switch {
	case req.All == (len(req.IDs) > 0):
		writeErr(w, http.StatusBadRequest, "bad_request", `name the notifications in "ids", or set "all"`)
		return
	case len(req.IDs) > maxReadIDs:
		writeErr(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("at most %d ids in one request", maxReadIDs))
		return
	}
	var (
		marked int
		err    error
	)
	if req.All {
		marked, err = h.notifications.MarkAllNotificationsRead(r.Context(), au.ID)
	} else {
		for _, id := range req.IDs {
			if !uuidPattern.MatchString(id) {
				writeErr(w, http.StatusNotFound, "not_found", "notification not found: nothing was marked")
				return
			}
		}
		marked, err = h.notifications.MarkNotificationsRead(r.Context(), au.ID, req.IDs)
	}
	switch {
	case errors.Is(err, store.ErrNotificationNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "notification not found: nothing was marked")
	case err != nil:
		slog.Error("mark notifications read", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to mark the notifications read")
	default:
		writeOK(w, notificationsRead{Marked: marked})
	}
}
