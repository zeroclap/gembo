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

// ErrTooManyDestinations is returned when a user already has as many
// destinations as may be added.
var ErrTooManyDestinations = errors.New("too many destinations")

// DestinationPatch changes a destination; a nil field keeps what there is.
// Switching one off gives up what waits to be sent to it, and switching it on
// clears why it was off and any hold.
type DestinationPatch struct {
	Name        *string
	Enabled     *bool
	MinSeverity *domain.Severity
	Topics      *[]string
	Minimal     *bool
	// Settings, encrypted, and Target are the address's and go together; they
	// also clear a hold the old receiver asked for.
	Settings *string
	Target   *string
}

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

	// The destinations notifications are pushed to (issue #358), each of one
	// user. GetDestination returns nil when the user has no such one.
	ListDestinations(ctx context.Context, userID string) ([]domain.Destination, error)
	GetDestination(ctx context.Context, userID, id string) (*domain.Destination, error)
	// CreateDestination stores d and fills its ID and times. It returns
	// ErrTooManyDestinations when the user has max of them already.
	CreateDestination(ctx context.Context, d *domain.Destination, max int) error
	// UpdateDestination returns nil when the user has no such destination.
	UpdateDestination(ctx context.Context, userID, id string, patch DestinationPatch) (*domain.Destination, error)
	// DeleteDestination removes it with its deliveries, and reports whether the
	// user had it.
	DeleteDestination(ctx context.Context, userID, id string) (bool, error)
	// RaiseTest stores n, prepared by internal/pkg/notify, as already read and
	// for destinationID alone, and returns its ID.
	RaiseTest(ctx context.Context, destinationID string, n domain.Notification) (string, error)
	// ListDeliveries is where one of the user's notifications was pushed, in
	// the order it was queued.
	ListDeliveries(ctx context.Context, userID, notificationID string) ([]domain.Delivery, error)
}

// NotifyPass is what one pass of notifier did.
type NotifyPass struct {
	Events   int         // deal events read
	Stored   []time.Time // when what each new notification says happened
	Numbered int         // notifications that joined the inbox
	Queued   int         // deliveries queued for them
	Failed   []error     // notifications that could not be stored; their events stay unread
}

// NotifierStore is what notifier does to the inbox. Implemented by PostgreSQL.
type NotifierStore interface {
	// NotifyPass reads at most limit unread deal events, stores the notifications
	// render makes of them, marks the events read, numbers every notification
	// that has no number and queues a delivery of each to every destination that
	// wants it (none for one older than domain.MaxPushAge), all in one
	// transaction that no other pass overlaps.
	NotifyPass(ctx context.Context, limit int, render func([]domain.NotifiableEvent) []domain.EventNotification) (NotifyPass, error)
	// SaveNotifierStatus stores the heartbeat, with the backlog as it is now, and
	// returns it.
	SaveNotifierStatus(ctx context.Context) (domain.NotifierStatus, error)
	// DeleteNotificationsBefore removes what was stored before t.
	DeleteNotificationsBefore(ctx context.Context, t time.Time) (int, error)

	// ClaimDeliveries takes up to limit deliveries that are due, at most one of
	// each destination and none of a destination that another send holds. A
	// destination's critical ones go before its warnings and those before the
	// rest, the oldest of each first. The claim lasts lease: what is not
	// finished by then is due again, so a sender that died loses nothing.
	ClaimDeliveries(ctx context.Context, lease time.Duration, limit int) ([]domain.ClaimedDelivery, error)
	// FinishDelivery records what became of a claimed delivery. It reports false,
	// and changes nothing, when the claim is no longer this one's.
	FinishDelivery(ctx context.Context, c domain.ClaimedDelivery, r domain.DeliveryResult) (bool, error)
}
