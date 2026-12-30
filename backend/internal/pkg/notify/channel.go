package notify

import (
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// The notifications about the channels themselves (issue #358).

// ChannelDisabled is that d was switched off at at, because its receiver said it
// is gone. It is for d's user.
func ChannelDisabled(d domain.Destination, at time.Time) domain.Notification {
	return domain.Notification{
		UserID: d.UserID, Topic: domain.TopicChannelDisabled,
		Title: "Channel switched off: " + d.Name,
		Body: fmt.Sprintf("The receiver of the %s channel %q answered that it is gone, so nothing more is sent to it. "+
			"Add it again, or once it answers, switch it on with: gembo notifications channels update %s -enable",
			d.Kind, d.Name, d.ID),
		DedupeKey:  "channel.disabled:" + d.ID + ":" + at.UTC().Format(time.RFC3339Nano),
		OccurredAt: at,
	}
}

// ChannelTest is the message of a test of the destination d, which the user asked
// for. It goes to d alone.
func ChannelTest(d domain.Destination, id string, at time.Time) domain.Notification {
	return domain.Notification{
		UserID: d.UserID, Topic: domain.TopicChannelTest,
		Title:      "Test of " + d.Name,
		Body:       "This is a test of a Gembo notification channel. Nothing happened.",
		DedupeKey:  "channel.test:" + d.ID + ":" + id,
		OccurredAt: at,
	}
}
