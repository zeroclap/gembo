package store

import (
	"context"
	"errors"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// ErrNotificationNotFound is returned when a notification that was named is not
// in the user's inbox.
var ErrNotificationNotFound = errors.New("notification not found")

// NotificationQuery is one page of a user's inbox. With After the page is the
// oldest ones numbered higher than it, in order, so that a reader that remembers
// the last number it saw misses none; without it, the newest first.
type NotificationQuery struct {
	After  *int64
	Before int64 // only lower numbers; 0 is no bound; not with After
	Unread bool
	// Severity, when set, is the least urgent severity wanted.
	Severity domain.Severity
	Limit    int
}

// NotificationPage is a page of the inbox. Next is the After, or the Before, of
// the following page, and 0 on the last. Unread counts the whole inbox.
type NotificationPage struct {
	Notifications []domain.Notification
	Next          int64
	Unread        int
}

// NotificationStore is each user's inbox (issue #356). Every read and change is
// of one user, and only of notifications that have a number. Implemented by
// PostgreSQL.
type NotificationStore interface {
	// RaiseNotifications stores ns, each prepared by internal/pkg/notify, all or
	// none. One whose user already has its dedupe key is left out.
	RaiseNotifications(ctx context.Context, ns ...domain.Notification) error

	ListNotifications(ctx context.Context, userID string, q NotificationQuery) (NotificationPage, error)
	// GetNotification returns nil when the user has no such notification.
	GetNotification(ctx context.Context, userID, id string) (*domain.Notification, error)
	// MarkNotificationsRead marks the named ones read and says how many were
	// unread. When one of them is not the user's it returns
	// ErrNotificationNotFound and marks none.
	MarkNotificationsRead(ctx context.Context, userID string, ids []string) (int, error)
	MarkAllNotificationsRead(ctx context.Context, userID string) (int, error)

	NotifierStatus(ctx context.Context) (domain.NotifierStatus, error)
}

// NotifyPass is what one pass of notifier did.
type NotifyPass struct {
	Events   int         // deal events read
	Stored   []time.Time // when what each new notification says happened
	Numbered int         // notifications that joined the inbox
	Failed   []error     // notifications that could not be stored; their events stay unread
}

// NotifierStore is what notifier does to the inbox. Implemented by PostgreSQL.
type NotifierStore interface {
	// NotifyPass reads at most limit unread deal events, stores the notifications
	// render makes of them, marks the events read and numbers every notification
	// that has no number, all in one transaction that no other pass overlaps.
	NotifyPass(ctx context.Context, limit int, render func([]domain.NotifiableEvent) []domain.EventNotification) (NotifyPass, error)
	// SaveNotifierStatus stores the heartbeat, with the backlog as it is now, and
	// returns it.
	SaveNotifierStatus(ctx context.Context) (domain.NotifierStatus, error)
	// DeleteNotificationsBefore removes what was stored before t.
	DeleteNotificationsBefore(ctx context.Context, t time.Time) (int, error)
}
