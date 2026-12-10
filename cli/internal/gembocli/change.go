package gembocli

// A size change and a margin transfer are requests: the API answers 202 with the
// position as it is, and position-manager makes them later. What came of one is
// then on the position, which -wait follows (issues #143 and #144).

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// changeFlags are what increase, reduce and add-margin take besides their
// arguments.
type changeFlags struct {
	yes  bool
	wait time.Duration
}

func (c *changeFlags) register(fs *flag.FlagSet, until string) {
	fs.BoolVar(&c.yes, "yes", false, "do not ask for confirmation")
	fs.DurationVar(&c.wait, "wait", 0, "then wait up to this long, like 5m, "+until+"; 0 does not wait")
}

func (a *app) checkChange(c changeFlags) error {
	if c.wait < 0 {
		return usagef("-wait must not be negative, not %s", c.wait)
	}
	return a.needYesForJSON(c.yes)
}

// positiveNumber reads the quantity or the amount of a change.
func positiveNumber(name, value string) (decimal.Decimal, error) {
	d, err := decimal.NewFromString(strings.TrimSpace(value))
	if err != nil || !d.IsPositive() {
		return decimal.Zero, usagef("%s must be a positive number, not %q", name, value)
	}
	return d, nil
}

// idAndNumber reads the two arguments of a change.
func idAndNumber(command, name string, rest []string) (string, decimal.Decimal, error) {
	if len(rest) != 2 || strings.TrimSpace(rest[0]) == "" {
		return "", decimal.Zero, usagef("%s takes a position ID and %s", command, name)
	}
	n, err := positiveNumber(name, rest[1])
	return strings.TrimSpace(rest[0]), n, err
}

func (a *app) fetchPosition(ctx context.Context, id string) (Position, error) {
	var p Position
	raw, err := a.call(ctx, http.MethodGet, positionPath(id, ""), nil, nil)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("read position: %w", err)
	}
	return p, nil
}

// requestChange asks for a change. It returns the API's reply and the position in
// it, which is as it was before the change.
func (a *app) requestChange(ctx context.Context, id, route string, body any) (json.RawMessage, Position, error) {
	var before Position
	raw, err := a.call(ctx, http.MethodPost, positionPath(id, route), nil, body)
	if err != nil {
		return nil, before, err
	}
	if err := json.Unmarshal(raw, &before); err != nil {
		return nil, before, fmt.Errorf("the change was asked for, but the reply could not be read: %w", err)
	}
	return raw, before, nil
}

// recordedFailure says that p tells of the failure of the request called what: a
// message of that request which was not on the position when it was made. The
// same message from an earlier request cannot be told from a new one, so it does
// not count.
func recordedFailure(p, before Position, what string) bool {
	return p.ErrorMessage != before.ErrorMessage &&
		(strings.HasPrefix(p.ErrorMessage, what+ChangeFailedNote) || strings.HasPrefix(p.ErrorMessage, what+ChangeNotSentNote))
}

// ended is a position that no change will reach any more.
func ended(s PositionStatus) bool {
	return s == PositionStatusClosed || s == PositionStatusFailed
}

// follow waits for what position-manager does with a request that was accepted.
func (a *app) follow(ctx context.Context, id string, timeout time.Duration, done judge) (*waited, error) {
	a.eprintf("Asked. Waiting up to %s for position-manager...\n", timeout)
	w := &waited{id: id}
	if err := a.await(ctx, done, timeout, []*waited{w}); err != nil {
		return nil, fmt.Errorf("the change was asked for, but what came of it is unknown: %w", err)
	}
	if w.raw == nil {
		return nil, fmt.Errorf("the change was asked for, but what came of it is unknown: %s", w.why)
	}
	return w, nil
}

// reportFollowed prints how a followed request ended: with -json the position as
// last read, and otherwise done when it went through, or missed and the rest. It
// fails unless it went through.
func (a *app) reportFollowed(w *waited, before Position, done, missed string, details ...string) error {
	if a.asJSON {
		if err := a.emit(w.raw); err != nil {
			return err
		}
		if !w.reached {
			a.eprintf("gembo: %s: %s\n", missed, clean(w.why))
			if w.p.ErrorMessage != "" {
				a.eprintf("gembo: the position's error: %s\n", clean(w.p.ErrorMessage))
			}
			return errReported
		}
		return nil
	}
	if w.reached {
		a.println(done)
		return nil
	}
	a.printf("%s: %s\n", missed, clean(w.why))
	for _, d := range details {
		a.printf("  %s\n", d)
	}
	if w.p.ErrorMessage != "" {
		old := ""
		if w.p.ErrorMessage == before.ErrorMessage {
			old = " (it said this before this was asked)"
		}
		a.printf("  error%s: %s\n", old, clean(w.p.ErrorMessage))
	}
	a.printf("See: %s\n", a.command("positions show "+clean(w.id)))
	return errReported
}
