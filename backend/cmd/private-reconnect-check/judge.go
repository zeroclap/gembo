package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
)

// busyMessages is how many stream messages the baseline must hold for the stream
// to be judged on delivering again after the outages. A position stream says
// nothing while nothing happens on the account, and the test accounts are flat:
// a stream that stays silent after the outages is then no evidence of anything.
const busyMessages = 5

// observation is what one venue's feed did through a run.
type observation struct {
	// Before is the feed's state at the end of the baseline, Settled the time a
	// stream is given to recover after the last outage, and After the end of the
	// run.
	Before, Settled, After positionfeed.State
	// OutageEnd is when the last outage ended: nothing could be dialled before.
	OutageEnd time.Time
	// BaselineStream and RecoveredStream are the stream messages heard in the
	// baseline and after the last outage.
	BaselineStream, RecoveredStream int
	// StartFailed is that the feed could not be started at all.
	StartFailed bool
}

// verdict is what a venue's observation says: what failed it, and what could not
// be judged.
type verdict struct {
	failures []string
	notices  []string
}

func (v verdict) ok() bool { return len(v.failures) == 0 }

// judge applies the rules.
//
// What fails a venue does not depend on what the account does:
//   - the stream was not open, or the REST floor not reading, before the outages,
//     so that there was nothing to cut;
//   - the outages did not end the session, which means that CCXT went on with
//     it on its own (issue #40), or that a connection it holds was not cut;
//   - no socket was opened after the last outage ended, or the stream went on
//     replacing sessions after it had had time to recover;
//   - the REST floor did not read again after the last outage.
//
// A stream that was busy in the baseline must also deliver again. A quiet one is
// not judged on that, and says so.
func judge(o observation) verdict {
	var v verdict
	fail := func(format string, args ...any) { v.failures = append(v.failures, fmt.Sprintf(format, args...)) }

	if o.StartFailed {
		fail("the position feed could not be started")
		return v
	}
	if o.Before.Stream.Sessions == 0 {
		fail("the adapter reports no stream sessions, so nothing was judged")
		return v
	}
	if o.Before.Stream.Opened.IsZero() {
		fail("the stream's socket was not open before the outages, so there was nothing to cut")
	}
	if o.Before.FloorAt.IsZero() {
		fail("no REST read of the positions completed before the outages")
	}
	if !v.ok() {
		return v
	}

	if o.After.Stream.Sessions <= o.Before.Stream.Sessions {
		fail("the outages did not end the stream's session (%d sessions before and after): CCXT may be reconnecting on its own (issue #40)",
			o.Before.Stream.Sessions)
	}
	if !o.After.Stream.Opened.After(o.OutageEnd) {
		fail("no socket was opened after the last outage ended")
	}
	if churn := o.After.Stream.Sessions - o.Settled.Stream.Sessions; churn > 0 {
		fail("the stream replaced %d sessions after it had had time to recover", churn)
	}
	if !o.After.FloorAt.After(o.OutageEnd) {
		fail("no REST read of the positions completed after the last outage ended")
	}

	switch {
	case o.BaselineStream < busyMessages:
		v.notices = append(v.notices,
			fmt.Sprintf("delivery was not judged: %d stream messages in the baseline, %d needed", o.BaselineStream, busyMessages))
	case o.RecoveredStream == 0:
		fail("%d stream messages in the baseline and none after the last outage", o.BaselineStream)
	}
	return v
}

// summary is the lines that say what the venue's stream did. It holds counts and
// times, never what the account holds, and no text a venue sent: the cause of a
// session's end is left to the logs.
func (o observation) summary() string {
	var b strings.Builder
	s := o.After.Stream
	fmt.Fprintf(&b, "stream sessions %d before the outages, %d after; %d after the settling time",
		o.Before.Stream.Sessions, s.Sessions, s.Sessions-o.Settled.Stream.Sessions)
	if !s.Opened.IsZero() {
		fmt.Fprintf(&b, "; latest socket opened %s after the last outage ended", since(s.Opened, o.OutageEnd))
	}
	fmt.Fprintf(&b, "\nstream messages: %d in the baseline, %d after the last outage", o.BaselineStream, o.RecoveredStream)
	if !o.After.FloorAt.IsZero() {
		fmt.Fprintf(&b, "\nlatest REST read %s after the last outage ended", since(o.After.FloorAt, o.OutageEnd))
	}
	return b.String()
}

// since says how long after ref at was, rounded, with a minus when it was before.
func since(at, ref time.Time) string {
	return at.Sub(ref).Round(100 * time.Millisecond).String()
}
