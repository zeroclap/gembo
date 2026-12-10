package gembocli

// A close, an open, a size change or a margin transfer is a request that
// position-manager carries out. This is how a script, or an operator after
// flatten, learns that it has, or that it will not. It only reads.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// waitTimeoutDefault is how long positions wait waits: as long as a close may
// take before it is reported as stuck.
const waitTimeoutDefault = staleAfterDefault

// pollEvery is how often a position that is waited for is read. Tests shorten it.
var pollEvery = time.Second

// waited is one position that is waited for.
type waited struct {
	id string
	// closeAsked is that a close is known to have been asked for, so that finding
	// the position held again means that it was put back.
	closeAsked bool

	raw     json.RawMessage // the last reading, nil before the first
	p       Position        // raw, read
	err     error           // why the last read failed, nil if it did not
	reached bool
	why     string // why it was not reached
	// pending says what has not happened yet, when the status does not.
	pending string
}

// judge says of a position just read whether what is waited for has happened, or
// why it will not by itself. Neither means that it may yet.
type judge func(w *waited) (reached bool, why string)

// untilStatus waits for a position to have a status.
func untilStatus(want PositionStatus) judge {
	return func(w *waited) (bool, string) { return w.settle(want) }
}

// settle judges a reading: whether it has the wanted status, or why it will not
// get there by itself. Neither means that it may yet.
func (w *waited) settle(want PositionStatus) (reached bool, why string) {
	p := w.p
	if want == PositionStatusFailed {
		switch p.Status {
		case PositionStatusFailed:
			return true, ""
		case PositionStatusPending, PositionStatusOpening:
			return false, ""
		}
		// Only an open that has not finished can fail.
		return false, "it will not fail: it is past opening"
	}
	if want == PositionStatusOpen {
		switch {
		case p.Status == PositionStatusPending, p.Status == PositionStatusOpening:
			return false, ""
		// One kept after a failed close or an open that was not undone is held,
		// and is not what was asked for.
		case p.Status == PositionStatusOpen && p.CloseReason != CloseReasonFailed:
			return true, ""
		}
		return false, "it will not open by itself"
	}
	switch p.Status {
	case PositionStatusClosed:
		return true, ""
	case PositionStatusFailed:
		return false, "it failed, so it will not be closed"
	case PositionStatusClosing:
		w.closeAsked = true
	case PositionStatusOpen, PositionStatusPartiallyOpen:
		// A close can be refused before the first reading, so what it left on the
		// position says so as well.
		if w.closeAsked || p.CloseReason == CloseReasonFailed || strings.HasPrefix(p.ErrorMessage, CloseNotSentNote) {
			return false, "it was not closed and is still held"
		}
	}
	return false, ""
}

// look reads a position once and reports whether there is nothing left to wait
// for. A read that fails is tried again, unless the API refuses to serve it.
func (a *app) look(ctx context.Context, w *waited, done judge) bool {
	raw, err := a.call(ctx, http.MethodGet, positionPath(w.id, ""), nil, nil)
	if err == nil {
		var p Position
		if err = json.Unmarshal(raw, &p); err == nil {
			w.raw, w.p, w.err = raw, p, nil
			w.reached, w.why = done(w)
			return w.reached || w.why != ""
		}
		err = fmt.Errorf("read position: %w", err)
	}
	// A read that the end of the wait cut short says nothing.
	if ctx.Err() != nil {
		return false
	}
	w.err = err
	if !passingFailure(err) {
		w.why = err.Error()
		return true
	}
	return false
}

// await reads the positions until each is where done wants it or will not get
// there, for at most timeout. What it found is on each of them. It fails only
// when it cannot sign in.
func (a *app) await(ctx context.Context, done judge, timeout time.Duration, positions []*waited) error {
	// Signed in first, so that a missing or ended sign-in is not retried until timeout.
	if _, err := a.api(); err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	left := slices.Clone(positions)
	for {
		left = slices.DeleteFunc(left, func(w *waited) bool { return a.look(limited, w, done) })
		if len(left) == 0 {
			return nil
		}
		select {
		case <-limited.Done():
			for _, w := range left {
				w.why = w.unfinished(ctx, timeout)
			}
			return nil
		case <-time.After(pollEvery):
		}
	}
}

// unfinished says why a wait ended with the position still under way.
func (w *waited) unfinished(ctx context.Context, timeout time.Duration) string {
	var why string
	switch {
	case ctx.Err() != nil:
		why = "stopped waiting"
	case w.raw != nil && w.pending != "":
		why = fmt.Sprintf("%s after %s", w.pending, timeout)
	case w.raw != nil:
		why = fmt.Sprintf("still %s after %s", w.p.Status, timeout)
	default:
		why = fmt.Sprintf("it could not be read in %s", timeout)
	}
	if w.err != nil {
		why += fmt.Sprintf("; the last read failed: %v", w.err)
	}
	return why
}

// reason is why it was not reached, with what the position itself says.
func (w *waited) reason() string {
	if w.p.ErrorMessage == "" {
		return w.why
	}
	return w.why + ": " + w.p.ErrorMessage
}

func (a *app) wait(ctx context.Context, args []string) error {
	var want string
	var timeout time.Duration
	fs := a.flags("positions wait", "gembo positions wait [-for closed|open|failed] [-timeout 5m] ID",
		"Wait until a position is closed, open or failed. It reads the position and sends\n"+
			"nothing. It exits 1 when the time is up, and at once when the position will not\n"+
			"get there by itself: it failed, or a close was not sent or failed and it is\n"+
			"still held. -for failed is for an open that is expected to be refused; it gives\n"+
			"up on a position that is past opening.\n")
	fs.StringVar(&want, "for", string(PositionStatusClosed), "the status to wait for: closed, open or failed")
	fs.DurationVar(&timeout, "timeout", waitTimeoutDefault, "how long to wait; -timeout before the command is for one request")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("positions wait", rest)
	if err != nil {
		return err
	}
	status := PositionStatus(want)
	if status != PositionStatusClosed && status != PositionStatusOpen && status != PositionStatusFailed {
		return usagef("-for must be %s, %s or %s, not %q", PositionStatusClosed, PositionStatusOpen, PositionStatusFailed, want)
	}
	if timeout <= 0 {
		return usagef("-timeout must be more than 0, not %s", timeout)
	}

	w := &waited{id: id}
	if err := a.await(ctx, untilStatus(status), timeout, []*waited{w}); err != nil {
		return err
	}
	if w.raw == nil {
		if w.err != nil {
			return w.err
		}
		return errors.New(w.why)
	}
	if a.asJSON {
		if err := a.emit(w.raw); err != nil {
			return err
		}
		if !w.reached {
			a.eprintf("gembo: position %s is not %s: %s\n", clean(id), status, clean(w.reason()))
			return errReported
		}
		return nil
	}
	if !w.reached {
		a.printf("Position %s is not %s: %s\nSee: %s\n", clean(id), status, clean(w.reason()), a.command("positions show "+clean(id)))
		return errReported
	}
	// A stepped open that stopped early is open, with the reason on it.
	note := ""
	if w.p.ErrorMessage != "" {
		note = " It notes: " + clean(w.p.ErrorMessage)
	}
	a.printf("Position %s is %s.%s\n", clean(id), w.p.Status, note)
	return nil
}
