package main

import (
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
)

var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// healthy is a run in which every rule is met by a stream that was quiet.
func healthy() observation {
	end := t0.Add(2 * time.Minute)
	before := positionfeed.State{
		FloorAt: t0.Add(time.Minute),
		Stream:  wsfeed.Snapshot{Sessions: 1, Opened: t0.Add(5 * time.Second)},
	}
	settled := positionfeed.State{
		FloorAt: end.Add(20 * time.Second),
		Stream:  wsfeed.Snapshot{Sessions: 6, Opened: end.Add(8 * time.Second)},
	}
	after := settled
	after.FloorAt = end.Add(50 * time.Second)
	return observation{Before: before, Settled: settled, After: after, OutageEnd: end}
}

func TestAStreamThatRecoversPasses(t *testing.T) {
	v := judge(healthy())
	if !v.ok() {
		t.Fatalf("failures %v", v.failures)
	}
	// It was quiet: that is said, not passed over.
	if len(v.notices) != 1 || !strings.Contains(v.notices[0], "delivery was not judged") {
		t.Errorf("notices %v", v.notices)
	}
}

func TestEachRuleFailsTheVenue(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*observation)
		want   string
	}{
		{"the feed did not start", func(o *observation) { o.StartFailed = true }, "could not be started"},
		{"the adapter reports no sessions", func(o *observation) { o.Before.Stream = wsfeed.Snapshot{} }, "reports no stream sessions"},
		{"no socket before the outages", func(o *observation) { o.Before.Stream.Opened = time.Time{} }, "was not open before the outages"},
		{"no REST read before the outages", func(o *observation) { o.Before.FloorAt = time.Time{} }, "no REST read of the positions completed before"},
		{"the outages ended no session", func(o *observation) {
			o.After.Stream.Sessions, o.Settled.Stream.Sessions = o.Before.Stream.Sessions, o.Before.Stream.Sessions
		}, "did not end the stream's session"},
		{"no socket after the last outage", func(o *observation) { o.After.Stream.Opened = o.OutageEnd.Add(-time.Second) }, "no socket was opened after"},
		{"the stream keeps replacing sessions", func(o *observation) { o.After.Stream.Sessions += 2 }, "replaced 2 sessions after it had had time to recover"},
		{"the floor stopped", func(o *observation) { o.After.FloorAt = o.OutageEnd.Add(-time.Second) }, "no REST read of the positions completed after"},
		{"a busy stream went silent", func(o *observation) { o.BaselineStream, o.RecoveredStream = busyMessages, 0 }, "none after the last outage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := healthy()
			tt.mutate(&o)
			v := judge(o)
			if v.ok() {
				t.Fatal("passed")
			}
			if got := strings.Join(v.failures, "; "); !strings.Contains(got, tt.want) {
				t.Errorf("failures %q, want %q", got, tt.want)
			}
		})
	}
}

func TestABusyStreamThatDeliversAgainPassesWithoutANotice(t *testing.T) {
	o := healthy()
	o.BaselineStream, o.RecoveredStream = 40, 3
	if v := judge(o); !v.ok() || len(v.notices) != 0 {
		t.Errorf("failures %v, notices %v", v.failures, v.notices)
	}
}

// A quiet account says nothing after the outages either; that is no failure.
func TestAQuietStreamIsNotFailedForStayingQuiet(t *testing.T) {
	o := healthy()
	o.BaselineStream, o.RecoveredStream = busyMessages-1, 0
	if v := judge(o); !v.ok() {
		t.Errorf("failures %v", v.failures)
	}
}

func TestTheSummaryHoldsCountsAndTimesOnly(t *testing.T) {
	o := healthy()
	o.After.Stream.EndCause = "the venue said: secret-looking text"
	got := o.summary()
	for _, want := range []string{
		"stream sessions 1 before the outages, 6 after; 0 after the settling time",
		"latest socket opened 8s after the last outage ended",
		"stream messages: 0 in the baseline, 0 after the last outage",
		"latest REST read 50s after the last outage ended",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "secret-looking") {
		t.Errorf("summary holds the end cause:\n%s", got)
	}
}
