package gembocli

// -watch, for the commands that show live data (issue #122). A command opts in
// by registering watchFlags and giving printOrWatch a function that makes one
// reading; repeating, redrawing and what a failed read means are all here. It
// only reads.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"time"
)

const defaultWatchInterval = 2 * time.Second

// clearScreen moves the cursor home and clears the screen. It is written to a
// terminal and nowhere else.
const clearScreen = "\x1b[H\x1b[2J"

const watchDescription = `
With -watch it reads again every -interval until Ctrl-C, which exits 0. On a
terminal the screen is redrawn; otherwise each reading is appended, and with
-json each is one line. A read that fails for a passing reason, such as an API
restart, is tried again and what was last read is marked STALE. A read the API
refuses, such as one with an ended session, stops the watch with exit 1.
`

type watchFlags struct {
	on       bool
	interval time.Duration
}

func (w *watchFlags) register(fs *flag.FlagSet) {
	fs.BoolVar(&w.on, "watch", false, "read again every -interval until Ctrl-C")
	fs.DurationVar(&w.interval, "interval", defaultWatchInterval, "how often -watch reads")
}

func (w *watchFlags) check(fs *flag.FlagSet) error {
	if flagSet(fs, "interval") && !w.on {
		return usagef("-interval needs -watch")
	}
	if w.interval <= 0 {
		return usagef("-interval must be more than 0, not %s", w.interval)
	}
	return nil
}

// flagSet is whether a flag was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// reading is one answer of a command: what it prints as text, and what it prints
// with -json.
type reading struct {
	text []byte
	data json.RawMessage
	// warning is why the answer is not to be relied on as it is, like an old
	// balance. It is said on stderr; a single run then exits 1, and a watch goes
	// on.
	warning string
}

// passingFailure is whether a failed read may succeed if it is tried again:
// anything but the API refusing the request, which it would do again.
func passingFailure(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	return apiErr.Status < 400 || apiErr.Status >= 500 || apiErr.Status == http.StatusTooManyRequests
}

// printOrWatch reads once and prints it, or with -watch goes on until it is
// interrupted.
func (a *app) printOrWatch(ctx context.Context, w watchFlags, read func(context.Context) (reading, error)) error {
	if !w.on {
		r, err := read(ctx)
		if err != nil {
			return err
		}
		if a.asJSON {
			if err := a.emit(r.data); err != nil {
				return err
			}
		} else {
			a.write(r.text)
		}
		if r.warning != "" {
			a.warn(r.warning)
			return errReported
		}
		return nil
	}
	// Signed in first, so that a missing or ended sign-in is not retried.
	if _, err := a.api(); err != nil {
		return err
	}
	var last *reading
	var lastAt time.Time
	for {
		r, err := read(ctx)
		// An interrupt is how a watch ends, and a read it cut short says nothing.
		if ctx.Err() != nil {
			return nil
		}
		switch {
		case err == nil:
			last, lastAt = &r, a.now()
			if err := a.drawReading(r, lastAt, w.interval); err != nil {
				return err
			}
			// After the reading, so that a redraw does not wipe it.
			if r.warning != "" {
				a.warn(r.warning)
			}
		case !passingFailure(err):
			return err
		default:
			a.drawStale(last, lastAt, err, w.interval)
		}
		// Nobody is reading any more; Run reports it.
		if a.writeErr != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(w.interval):
		}
	}
}

func (a *app) warn(warning string) {
	a.eprintf("gembo: %s\n", warning)
}

// drawReading shows one successful reading of a watch.
func (a *app) drawReading(r reading, at time.Time, interval time.Duration) error {
	if a.asJSON {
		var line bytes.Buffer
		if err := json.Compact(&line, r.data); err != nil {
			return fmt.Errorf("encode output: %w", err)
		}
		line.WriteByte('\n')
		a.write(line.Bytes())
		return nil
	}
	var out bytes.Buffer
	if a.p.StdoutIsTerminal {
		out.WriteString(clearScreen)
		fmt.Fprintf(&out, "Watching %s, read at %s (every %s; Ctrl-C stops)\n\n", a.target, ts(at), interval)
	} else {
		fmt.Fprintf(&out, "--- %s, read at %s ---\n", a.target, ts(at))
	}
	out.Write(r.text)
	a.write(out.Bytes())
	return nil
}

// drawStale says that a read failed, so that what was read before is not taken
// for current. last is nil when nothing has been read yet.
func (a *app) drawStale(last *reading, lastAt time.Time, cause error, interval time.Duration) {
	state := "nothing has been read yet"
	if last != nil {
		state = fmt.Sprintf("STALE, nothing read since %s (%s ago)", ts(lastAt), spanText(max(0, a.now().Sub(lastAt))))
	}
	line := fmt.Sprintf("%s: %s", state, clean(cause.Error()))
	switch {
	case a.asJSON:
		// stdout holds readings only, so a reader takes no line for a new one.
		a.eprintf("gembo: %s\n", line)
	case a.p.StdoutIsTerminal:
		var out bytes.Buffer
		out.WriteString(clearScreen)
		fmt.Fprintf(&out, "Watching %s: %s\nTrying again every %s; Ctrl-C stops\n", a.target, line, interval)
		if last != nil {
			out.WriteByte('\n')
			out.Write(last.text)
		}
		a.write(out.Bytes())
	default:
		a.printf("--- %s, %s ---\n", a.target, line)
	}
}
