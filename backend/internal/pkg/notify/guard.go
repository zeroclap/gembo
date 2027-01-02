package notify

import (
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// The notifications of the platform's halt. They are of no user, position or
// deal: whoever stores one stores it for every user. They carry the message for
// users and never the halt's note, who halted or a figure (issue #398).

// haltedFact is what every message of a halt says, whatever its writer said.
const haltedFact = "No order that opens or increases a position is sent until trading resumes. Closing still works."

// Halted is that nothing opens or grows any more, since h started.
func Halted(h domain.PlatformHalt) domain.Notification {
	return halted(h, "Trading halted", h.StartedAt, h.StartedAt.UTC().Format(time.RFC3339Nano))
}

// HaltUpdated tells of the halt h again, as staff changed it and asked.
func HaltUpdated(h domain.PlatformHalt) domain.Notification {
	return halted(h, "Trading halt updated", h.UpdatedAt,
		h.StartedAt.UTC().Format(time.RFC3339Nano)+":"+h.UpdatedAt.UTC().Format(time.RFC3339Nano))
}

func halted(h domain.PlatformHalt, title string, at time.Time, key string) domain.Notification {
	body := haltedFact
	if message := strings.TrimSpace(h.Message); message != "" {
		if !strings.ContainsAny(message[len(message)-1:], ".!?") {
			message += "."
		}
		body = message + " " + haltedFact
	}
	if h.ExpectedBack != nil {
		body += " Trading is expected back " + h.ExpectedBack.UTC().Format("2 Jan 2006 15:04") + " UTC."
	}
	return domain.Notification{
		Topic: domain.TopicGuardHalted, Title: title, Body: body,
		Data: data(struct {
			Kind         domain.HaltKind `json:"kind"`
			Since        time.Time       `json:"since"`
			ExpectedBack *time.Time      `json:"expected_back,omitempty"`
		}{h.Kind, h.StartedAt.UTC(), h.ExpectedBack}),
		DedupeKey: "guard.halted:" + key, OccurredAt: at,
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
