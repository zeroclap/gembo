package e2epublic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// RunConfig is a complete run: what to require and what to start.
type RunConfig struct {
	Spec   Spec
	Stack  StackConfig
	Commit string    // build identity, printed in the evidence
	Out    io.Writer // progress lines; nil discards
}

// Run starts the stack, observes it for the spec's window, and judges it.
//
// The returned error is for harness failures: the run could not be carried
// out (no redis-server, a binary was not built, interrupted). A run that was
// carried out and found the data wanting, including a collector or API that
// crashed, returns a failing Report and a nil error.
func Run(ctx context.Context, rc RunConfig) (Report, error) {
	if err := rc.Spec.Validate(); err != nil {
		return Report{}, err
	}
	out := rc.Out
	if out == nil {
		out = io.Discard
	}
	rc.Stack.Exchange = rc.Spec.Exchange
	rc.Stack.Policy = rc.Spec.Policy()

	progress := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }

	progress("starting redis, market-data-collector (%s) and api for %s", rc.Stack.Mode, rc.Spec.Exchange)
	started := time.Now()
	stack, err := StartStack(ctx, rc.Stack)
	if err != nil {
		var exit *ProcessExitError
		if errors.As(err, &exit) {
			// A product process died while starting: a finding, with its log.
			rep := Evaluate(rc.Spec, Data{Extra: []Violation{violation(AreaStack, "", KindProcessExited, "%v", exit)}})
			rep.Mode, rep.Commit, rep.Elapsed, rep.LogTail = rc.Stack.Mode, rc.Commit, time.Since(started), exit.LogTail
			return rep, nil
		}
		return Report{}, err
	}
	defer stack.Stop()

	progress("stack is up after %s; observing %s for %s",
		time.Since(started).Round(100*time.Millisecond), rc.Spec.Exchange, rc.Spec.Window)
	api := NewAPIClient(stack.APIURL, stack.Token)
	data := Gather(ctx, rc.Spec, api, stack.Reader(), stack.Alive)
	progress("reading %s's funding history", rc.Spec.Exchange)
	data.History = GatherHistory(ctx, rc.Spec, historyReader(rc.Stack))
	progress("waiting for the collector to have stored it")
	replay, wait := rc.Stack.Mode == ModeReplay, storedWaitLive
	if replay {
		wait = storedWaitReplay
	}
	data.Stored = GatherStoredHistory(ctx, rc.Spec, replay, api, stack.HistoryStore(), wait, stack.Alive)
	if err := ctx.Err(); err != nil {
		return Report{}, fmt.Errorf("e2e run interrupted: %w", err)
	}

	rep := Evaluate(rc.Spec, data)
	rep.Mode, rep.Commit, rep.Elapsed = rc.Stack.Mode, rc.Commit, time.Since(started)
	if !rep.Passed() {
		rep.LogTail = stack.LogTail(25)
	}
	return rep, nil
}
