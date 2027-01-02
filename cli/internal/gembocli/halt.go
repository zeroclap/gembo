package gembocli

// The platform halt (issue #398), which is staff's, and gembo-admin's alone
// (issue #401): "halt", "halt change", "halt show", "halt history" and "resume"
// ask the admin API. A user stops only their own trading, with "gembo trading
// pause".

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const haltPath = "/v1/order-guard/halt"

const haltDescription = `Stop, for every user, whatever opens or adds to a position. Closing,
reducing, stop-losses, exit rules and added margin go on. It asks once, with the
message users are told; -yes goes ahead without asking.

-kind is incident (the default) or maintenance. Without -message users are told
the suggested text of the kind. -back is when trading is expected back, as a
time like 2027-01-02T15:00:00Z or a wait from now like 90m. -note is seen by
staff alone.

  gembo-admin halt change    change the message, the time or the note while halted
  gembo-admin halt show      the halt that holds, and what waits for it to end
  gembo-admin halt history   every earlier halt
  gembo-admin resume         end the halt
`

// parseBack reads -back: a time, or how long from now.
func (a *app) parseBack(value string) (time.Time, error) {
	if d, err := time.ParseDuration(value); err == nil {
		if d <= 0 {
			return time.Time{}, usagef("-back must be in the future, not %s from now", value)
		}
		return a.now().Add(d).UTC().Truncate(time.Second), nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, usagef("-back is a time like 2027-01-02T15:00:00Z or a wait like 90m, not %q", value)
	}
	return t.UTC(), nil
}

// notAdmin says of an API that has no such route that it is not the admin API:
// the private one answers a read of the halt as a route it does not have.
func notAdmin(err error) error {
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusMethodNotAllowed) {
		return fmt.Errorf("this API has no platform halt: that is the admin API's (name it with -api, or \"gembo-admin api use NAME\"): %w", err)
	}
	return err
}

func (a *app) readHalt(ctx context.Context) (HaltStatus, json.RawMessage, error) {
	var s HaltStatus
	raw, err := a.call(ctx, http.MethodGet, haltPath, nil, nil)
	if err != nil {
		return s, nil, notAdmin(err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, nil, fmt.Errorf("read the halt: %w", err)
	}
	return s, raw, nil
}

// refusedBy is whether the API said no to this run, rather than could not
// answer.
func refusedBy(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500
}

func (a *app) halt(ctx context.Context, args []string) error {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch sub, rest := args[0], args[1:]; sub {
		case "change":
			return a.haltChange(ctx, rest)
		case "show":
			return a.haltShow(ctx, rest)
		case "history":
			return a.haltHistory(ctx, rest)
		default:
			return usagef("unknown halt subcommand %q: change, show or history, or flags alone to halt", sub)
		}
	}

	var kind, message, back, note string
	var yes bool
	fs := a.flags("halt", "gembo-admin halt [-kind incident|maintenance] [-message TEXT] [-back TIME|WAIT] [-note TEXT] [-yes]", haltDescription)
	fs.StringVar(&kind, "kind", string(HaltIncident), "incident or maintenance")
	fs.StringVar(&message, "message", "", "what every user is told; without it the suggested text of the kind")
	fs.StringVar(&back, "back", "", "when trading is expected back: a time (2027-01-02T15:00:00Z) or a wait from now (90m)")
	fs.StringVar(&note, "note", "", "what staff alone see")
	fs.StringVar(&note, "reason", "", "the same as -note")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("halt takes flags only, not %q", rest[0])
	}
	if !slices.Contains([]HaltKind{HaltIncident, HaltMaintenance}, HaltKind(kind)) {
		return usagef("-kind is %s or %s, not %q", HaltIncident, HaltMaintenance, kind)
	}
	body := map[string]any{"kind": kind, "message": message, "note": note}
	var expected *time.Time
	if back != "" {
		t, err := a.parseBack(back)
		if err != nil {
			return err
		}
		expected, body["expected_back"] = &t, t
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if !yes {
		if err := a.confirmHalt(ctx, HaltKind(kind), message, expected); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPost, haltPath, nil, body)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var reply HaltReply
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Halt == nil {
		return fmt.Errorf("the API accepted the halt, and its reply cannot be read: run %q", a.command("halt show"))
	}
	if reply.Started {
		a.printf("Trading is HALTED for every user of %s since %s.\n", a.target, ts(reply.Halt.StartedAt))
	} else {
		a.printf("Trading was already halted on %s, since %s, so nothing changed.\n", a.target, ts(reply.Halt.StartedAt))
	}
	a.printHalt(*reply.Halt)
	a.printWaiting(reply.Waiting)
	a.printf("Change what users are told: %s. Resume: %s.\n", a.command("halt change"), a.command("resume"))
	return nil
}

// confirmHalt asks once before a halt, naming what users are told. The read
// before it is for that question alone: when the API does not answer it, the
// question is asked all the same, so that a halt is not lost to a read.
func (a *app) confirmHalt(ctx context.Context, kind HaltKind, message string, expected *time.Time) error {
	status, _, err := a.readHalt(ctx)
	switch {
	case err != nil && (refusedBy(err) || a.client == nil):
		return err
	case err != nil:
		a.eprintf("%s: warning: the present halt could not be read: %s\n", a.prog.name, clean(err.Error()))
	case status.Halted:
		// Halting again changes nothing: the request says so, so there is nothing
		// to ask about.
		return nil
	}
	told := message
	if strings.TrimSpace(told) == "" {
		told = status.SuggestedMessages[kind]
	}
	if told == "" {
		told = "the suggested text of a " + string(kind) + " halt"
	} else {
		told = strconv.Quote(clean(told))
	}
	back := ""
	if expected != nil {
		back = fmt.Sprintf(", and that it is expected back %s", ts(*expected))
	}
	return a.confirm(fmt.Sprintf("Halt trading for every user of %s? Users are told %s%s.", a.target, told, back))
}

func (a *app) printHalt(h PlatformHalt) {
	a.printf("  kind        %s\n", clean(string(h.Kind)))
	if h.Source == HaltByGuard {
		a.println("  started by  the order guard, by itself")
	} else if h.StartedBy != "" {
		a.printf("  started by  %s\n", clean(h.StartedBy))
	}
	a.printf("  message     %s\n", orDash(clean(h.Message)))
	a.printf("  expected    %s\n", tsPtr(h.ExpectedBack))
	a.printf("  note        %s\n", orDash(clean(h.Note)))
	if h.UpdatedAt.After(h.StartedAt) {
		a.printf("  changed     %s by %s\n", ts(h.UpdatedAt), orDash(clean(h.UpdatedBy)))
	}
}

func waitingText(w HaltWaiting) string {
	trades, entries := "trades", "entries"
	if w.Trades == 1 {
		trades = "trade"
	}
	if w.Entries == 1 {
		entries = "entry"
	}
	return fmt.Sprintf("%d waiting %s and %d %s by rules", w.Trades, trades, w.Entries, entries)
}

func (a *app) printWaiting(w HaltWaiting) {
	a.printf("Over all users, %s can open once trading resumes.\n", waitingText(w))
}

func (a *app) haltChange(ctx context.Context, args []string) error {
	var message, back, note string
	var notify, yes bool
	fs := a.flags("halt change", "gembo-admin halt change [-message TEXT] [-back TIME|WAIT|none] [-note TEXT] [-notify] [-yes]",
		"Change the halt that holds. Only what is given changes. With -notify every user\nis told again, with the message and time as they then are; without it they are\nnot. It asks once; -yes goes ahead without asking.\n")
	fs.StringVar(&message, "message", "", "what users are told; \"\" goes back to the suggested text")
	fs.StringVar(&back, "back", "", "when trading is expected back: a time, a wait from now, or none to take it away")
	fs.StringVar(&note, "note", "", "what staff alone see")
	fs.BoolVar(&notify, "notify", false, "tell every user again")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("halt change takes flags only, not %q", rest[0])
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	body := map[string]any{}
	if given["message"] {
		body["message"] = message
	}
	if given["note"] {
		body["note"] = note
	}
	if given["back"] {
		switch back {
		case "none":
			body["expected_back"] = ""
		default:
			t, err := a.parseBack(back)
			if err != nil {
				return err
			}
			body["expected_back"] = t.Format(time.RFC3339)
		}
	}
	if len(body) == 0 && !notify {
		return usagef("halt change needs -message, -back, -note or -notify")
	}
	body["notify"] = notify
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if !yes {
		// Signing in is checked first, and the question names the API.
		if _, err := a.api(); err != nil {
			return err
		}
		if err := a.confirm(changeQuestion(a.target, body)); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPatch, haltPath, nil, body)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var status HaltStatus
	if err := json.Unmarshal(raw, &status); err != nil || status.Halt == nil {
		return fmt.Errorf("the API changed the halt, and its reply cannot be read: run %q", a.command("halt show"))
	}
	if notify {
		a.println("Changed, and every user is told again.")
	} else {
		a.println("Changed. Users are not told again (-notify does that).")
	}
	a.printHalt(*status.Halt)
	return nil
}

// changeQuestion is what "halt change" asks before it sends body.
func changeQuestion(t *apiTarget, body map[string]any) string {
	var changes []string
	if message, ok := body["message"].(string); ok {
		told := "the suggested text"
		if strings.TrimSpace(message) != "" {
			told = strconv.Quote(clean(message))
		}
		changes = append(changes, "the message to "+told)
	}
	if back, ok := body["expected_back"].(string); ok {
		if back == "" {
			back = "not stated"
		}
		changes = append(changes, "the time it is expected back to "+back)
	}
	if _, ok := body["note"]; ok {
		changes = append(changes, "the note of staff")
	}
	what := "Tell every user of the halt again"
	if len(changes) > 0 {
		what = "Change " + strings.Join(changes, ", ") + " of the halt"
		if body["notify"] == true {
			what += ", and tell every user again,"
		}
	}
	return fmt.Sprintf("%s on %s?", what, t)
}

func (a *app) haltShow(ctx context.Context, args []string) error {
	fs := a.flags("halt show", "gembo-admin halt show", "The halt that holds, and what waits for it to end.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("halt show takes no arguments, not %q", rest[0])
	}
	status, raw, err := a.readHalt(ctx)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	if !status.Halted || status.Halt == nil {
		a.printf("Trading is not halted on %s.\n", a.target)
		return nil
	}
	a.printf("Trading is HALTED for every user of %s since %s.\n", a.target, ts(status.Halt.StartedAt))
	a.printHalt(*status.Halt)
	a.printWaiting(status.Waiting)
	return nil
}

func (a *app) haltHistory(ctx context.Context, args []string) error {
	var limit int
	fs := a.flags("halt history", "gembo-admin halt history [-limit N]", "The halts of the platform, the latest first.\n")
	fs.IntVar(&limit, "limit", 20, "how many halts, 500 at most")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("halt history takes flags only, not %q", rest[0])
	}
	if limit < 1 {
		return usagef("-limit must be at least 1, not %d", limit)
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/order-guard/halts", url.Values{"limit": {strconv.Itoa(limit)}}, nil)
	if err != nil {
		return notAdmin(err)
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var halts []PlatformHalt
	if err := json.Unmarshal(raw, &halts); err != nil {
		return fmt.Errorf("read the halts: %w", err)
	}
	if len(halts) == 0 {
		a.println("No halt is recorded.")
		return nil
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("STARTED\tENDED\tKIND\tSTARTED BY\tENDED BY\tMESSAGE")
	for _, h := range halts {
		ended := "holds"
		if h.EndedAt != nil {
			ended = ts(*h.EndedAt)
		}
		by := orDash(clean(h.StartedBy))
		if h.Source == HaltByGuard {
			by = "order guard"
		}
		tw.row("%s\t%s\t%s\t%s\t%s\t%s", ts(h.StartedAt), ended, clean(string(h.Kind)), by,
			orDash(clean(h.EndedBy)), orDash(clean(h.Message)))
	}
	tw.flush()
	a.write(out.Bytes())
	return nil
}

func (a *app) resume(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("resume", "gembo-admin resume [-yes]", "End the halt. It first says how many waiting trades and entries by rules can\nthen open, over all users, and asks. Whether anything is then sent still depends\non the order guard's mode, its caps and the switch of each automatic path.\n")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("resume takes no arguments, not %q", rest[0])
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	// Resuming lets orders go, so it is not asked for without knowing what can
	// then open: a read that fails stops here.
	status, raw, err := a.readHalt(ctx)
	if err != nil {
		return err
	}
	if !status.Halted || status.Halt == nil {
		// Nothing is sent: a halt made since that read is not this run's to end.
		if a.asJSON {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				return fmt.Errorf("read the halt: %w", err)
			}
			m["resumed"], m["ended"] = false, nil
			return a.emit(m)
		}
		a.printf("Trading is not halted on %s: nothing to resume.\n", a.target)
		return nil
	}
	if !yes {
		a.eprintf("Trading has been halted since %s: %s\n", ts(status.Halt.StartedAt), orDash(clean(status.Halt.Message)))
		a.eprintf("Over all users, %s can open once it resumes. Each still needs its own conditions to hold.\n", waitingText(status.Waiting))
		if err := a.confirm(fmt.Sprintf("Resume trading for every user of %s?", a.target)); err != nil {
			return err
		}
	}
	raw, err = a.call(ctx, http.MethodPost, "/v1/order-guard/resume", nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var reply ResumeReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("the API resumed, and its reply cannot be read: run %q", a.command("halt show"))
	}
	if !reply.Resumed {
		a.printf("Trading was not halted any more on %s: nothing changed.\n", a.target)
		return nil
	}
	a.printf("Trading resumed for every user of %s. %s could open then.\n", a.target, waitingText(reply.Waiting))
	return nil
}
