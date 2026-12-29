package notify

import (
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// The notifications of the order guard's halt. They are of no user, position or
// deal: whoever stores one stores it for every user.

// Halted is that nothing opens or grows any more, since at. reason is what set
// the halt, an operator's words or the guard's figures.
func Halted(reason string, at time.Time) domain.Notification {
	body := "No order that opens or increases a position is sent until the halt is cleared. Closing still works."
	if reason != "" {
		body = "Reason: " + reason + ". " + body
	}
	return domain.Notification{
		Topic: domain.TopicGuardHalted, Title: "Trading halted", Body: body,
		DedupeKey: "guard.halted:" + at.UTC().Format(time.RFC3339Nano), OccurredAt: at,
	}
}

// Resumed is that the halt that began at haltedAt was cleared, at at.
func Resumed(haltedAt, at time.Time) domain.Notification {
	return domain.Notification{
		Topic: domain.TopicGuardResumed, Title: "Trading resumed",
		Body:      "The halt was cleared: orders that open or increase a position are sent again, within the order guard's limits.",
		DedupeKey: "guard.resumed:" + haltedAt.UTC().Format(time.RFC3339Nano), OccurredAt: at,
	}
}
