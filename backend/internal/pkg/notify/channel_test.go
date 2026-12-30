package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestTheNotificationsAboutChannels(t *testing.T) {
	at := time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)
	d := domain.Destination{ID: "d-1", UserID: "u-1", Kind: domain.ChannelWebhook, Name: "pager"}
	off, test := ChannelDisabled(d, at), ChannelTest(d, "t-1", at)
	for _, n := range []*domain.Notification{&off, &test} {
		if err := Prepare(n); err != nil {
			t.Fatal(err)
		}
		if n.UserID != "u-1" || !strings.Contains(n.Title, "pager") || !n.OccurredAt.Equal(at) {
			t.Errorf("%+v", n)
		}
	}
	if off.Severity != domain.SeverityWarning || !strings.Contains(off.Body, "channels update d-1 -enable") {
		t.Errorf("switched off: %+v", off)
	}
	if test.Severity != domain.SeverityInfo || test.DedupeKey == ChannelTest(d, "t-2", at).DedupeKey {
		t.Errorf("test: %+v", test)
	}
	// Switched off again later, the user is told again.
	if ChannelDisabled(d, at.Add(time.Nanosecond)).DedupeKey == off.DedupeKey {
		t.Error("the same key for two times")
	}
}

func TestATopicPatternMustMatchATopic(t *testing.T) {
	for _, p := range []string{"*", "position.*", "position.closed", "order.unknown", "channel.*"} {
		if err := CheckTopicPattern(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "position", "position*", "pos.*", "nothing.*", ".*", "position.closed.*", "*.closed"} {
		if err := CheckTopicPattern(p); err == nil {
			t.Errorf("%q was taken", p)
		}
	}
}

func TestWhatADestinationWants(t *testing.T) {
	n := domain.Notification{Topic: domain.TopicPositionCloseFailed, Severity: domain.SeverityCritical}
	info := domain.Notification{Topic: domain.TopicPositionClosed, Severity: domain.SeverityInfo}
	off := domain.Notification{Topic: domain.TopicChannelDisabled, Severity: domain.SeverityWarning}
	all := domain.Destination{Enabled: true, MinSeverity: domain.SeverityInfo}
	for _, tt := range []struct {
		name string
		d    domain.Destination
		want []bool // n, info, off
	}{
		{"everything", all, []bool{true, true, true}},
		{"off", domain.Destination{MinSeverity: domain.SeverityInfo}, []bool{false, false, false}},
		{"urgent", domain.Destination{Enabled: true, MinSeverity: domain.SeverityCritical}, []bool{true, false, false}},
		{"warnings", domain.Destination{Enabled: true, MinSeverity: domain.SeverityWarning}, []bool{true, false, true}},
		{"a topic", domain.Destination{Enabled: true, MinSeverity: domain.SeverityInfo, Topics: []string{"position.closed"}},
			[]bool{false, true, true}},
		{"two", domain.Destination{Enabled: true, MinSeverity: domain.SeverityInfo,
			Topics: []string{"margin.failed", "position.*"}}, []bool{true, true, true}},
		{"another", domain.Destination{Enabled: true, MinSeverity: domain.SeverityInfo, Topics: []string{"deal.*"}},
			[]bool{false, false, true}},
	} {
		for i, x := range []domain.Notification{n, info, off} {
			if got := tt.d.Wants(x); got != tt.want[i] {
				t.Errorf("%s wants %s: %v", tt.name, x.Topic, got)
			}
		}
	}
}
