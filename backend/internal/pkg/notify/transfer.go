package notify

import (
	"fmt"
	"strings"

	"github.com/zeroclap/gembo/internal/domain"
)

// What is said of a move that Gembo sends (issue #384): the coin, the amount and
// the venue, and never an account's name or id.

func moveOf(t domain.Transfer) string {
	venue := t.From.ExchangeID
	if venue != "" {
		venue = " at " + strings.ToUpper(venue[:1]) + venue[1:]
	}
	return fmt.Sprintf("%s %s%s", t.Amount, t.Coin, venue)
}

func moveNote(t domain.Transfer, topic domain.NotificationTopic, title, body, key string) domain.Notification {
	return domain.Notification{
		Topic: topic, Title: title, Body: body, Venue: t.From.ExchangeID,
		Data:      data(map[string]string{"transfer_id": t.ID, "coin": t.Coin, "amount": t.Amount.String()}),
		DedupeKey: string(topic) + ":" + t.ID + key, GroupKey: "transfer:" + t.ID, OccurredAt: t.UpdatedAt,
	}
}

// MoveDone is that all of a move has arrived.
func MoveDone(t domain.Transfer) domain.Notification {
	return moveNote(t, domain.TopicTransferDone, "Money moved", moveOf(t)+" arrived.", "")
}

// MoveFailed is that the venue did not make step n of a move: nothing more of it
// is sent.
func MoveFailed(t domain.Transfer, n int) domain.Notification {
	return moveNote(t, domain.TopicTransferFailed, "A move did not go through",
		fmt.Sprintf("Step %d of the move of %s was not made. Nothing more of it is sent: look at it (gembo transfers show), "+
			"and continue or cancel it.", n, moveOf(t)), fmt.Sprintf(":%d:%d", n, attempts(t, n)))
}

// MoveStopped is that wallet-manager will send nothing more of a move until it
// is confirmed again, for the reason of a code.
func MoveStopped(t domain.Transfer, reason string) domain.Notification {
	at := ""
	if t.Send != nil && t.Send.ApprovedAt != nil {
		at = ":" + t.Send.ApprovedAt.UTC().Format("20060102T150405.000000")
	}
	return moveNote(t, domain.TopicTransferFailed, "A move stopped",
		fmt.Sprintf("Nothing more of the move of %s is sent (%s): look at it (gembo transfers show), and continue or cancel it.",
			moveOf(t), reason), ":stopped"+at)
}

// MoveUnknown is that whether step n of a move was made is not known.
func MoveUnknown(t domain.Transfer, n int) domain.Notification {
	return moveNote(t, domain.TopicTransferUnknown, "A move's outcome is not known",
		fmt.Sprintf("The venue has not said what became of step %d of the move of %s. It is not sent again. Check the venue, "+
			"and then say what became of it (gembo transfers resolve).", n, moveOf(t)), fmt.Sprintf(":%d:%d", n, attempts(t, n)))
}

func attempts(t domain.Transfer, n int) int {
	if t.Send != nil {
		for _, s := range t.Send.Steps {
			if s.N == n {
				return s.Attempts
			}
		}
	}
	return 0
}
