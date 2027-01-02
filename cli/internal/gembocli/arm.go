package gembocli

// deals arm (issue #216): a deal that waits, with nothing sent, until
// position-manager finds its conditions met and opens it. This command only
// asks for it; the API stores it and position-manager decides.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const armDescription = `Arm a deal: an open that position-manager makes by itself, with real orders,
once its conditions are met, and not after it expires. Nothing is sent when it
is armed. position-manager must be running with armed entry switched on
(ORDER_GUARD_ARMED_ENTRY) and the order guard must allow the open; while either
does not hold, the deal waits.

The open is described as for positions open: -symbol, -long and -short, or a
REF, the size, and for a spread position -target-spread or -stop-loss-spread.
It is checked against both venues' limits now. Required, besides:

  -min-net-apr or -min-net-spread   the edge after fees to wait for
  -max-impact                       the most, in percent, that the average fill
                                    of each order may be from the middle of its
                                    book; both books are read before each order
  -expires-in or -expires-at        until when it waits; the API allows at most
                                    24h from now

With -enter the deal is entered and exited by rules on funding and spread
instead, and no edge is waited for:

  -enter "funding_apr > 5 and spread > 1"   enter while a rule holds; repeat
  -chunk 100                                in chunks of this size
  -exit "spread < 0"                        exit while a rule holds, in chunks
  -exit-all "funding_apr < 0"               or all at once when it holds
  -stop-loss-spread 3 -max-hold 7d -at-max-hold close

A figure is funding_apr, funding_8h, spread or, to enter, net_apr; see "rules
add -h". Each chunk goes only while a whole rule holds. -max-hold and
-at-max-hold are required with exit rules.

-min-top-usd also waits until that much can be traded at the quoted prices, and
-max-offer-age until the older quote behind the opportunity is at most that old;
quotes older than position-manager's limit (10s unless configured) are never
acted on.

position-manager reads the opportunity itself, with its own quotes: what is shown
here is only what it is now. It opens only while both legs' position feeds are
current and both books are within -max-impact, and a stepped open stops before
a portion when the offer no longer meets the deal. It enters a deal once. "deals
show" says what holds it, "deals cancel" ends it, and a platform halt or a pause
of your own trading keeps it from opening without cancelling it.
`

// armFlags are the flags deals arm has besides those of an open.
type armFlags struct {
	expiresIn time.Duration
	expiresAt string
	minTop    string
}

// check holds the flags of an arm to what the API requires, and returns the
// time it expires at when that was given as one.
func (f *armFlags) check(o *openFlags, byRules bool) (time.Time, error) {
	var at time.Time
	if least, flagName := o.minimum(); least == nil && !byRules {
		return at, usagef("deals arm needs %s: the edge the deal waits for", flagName)
	}
	if o.limit() == "" {
		return at, usagef("deals arm needs -max-impact: the deal is opened with nobody watching")
	}
	switch {
	case (f.expiresIn == 0) == (f.expiresAt == ""):
		return at, usagef("give one of -expires-in and -expires-at: a deal does not wait forever")
	case f.expiresIn < 0:
		return at, usagef("-expires-in must be positive")
	}
	if f.expiresAt != "" {
		t, err := time.Parse(time.RFC3339, f.expiresAt)
		if err != nil {
			return at, usagef("-expires-at %q is not a time like 2026-12-01T12:00:00Z", f.expiresAt)
		}
		at = t
	}
	if f.minTop != "" {
		if d, err := decimal.NewFromString(f.minTop); err != nil || !d.IsPositive() {
			return at, usagef("-min-top-usd %q is not a positive number", f.minTop)
		}
	}
	return at, nil
}

func (a *app) dealsArm(ctx context.Context, args []string) error {
	var (
		o openFlags
		f armFlags
	)
	fs := a.flags("deals arm", "gembo deals arm [REF] [flags]", armDescription)
	o.register(fs, true)
	// An armed deal is opened with nobody watching: -yes is of the question to
	// arm it, not of the open.
	fs.Lookup("yes").Usage = "do not ask for confirmation"
	fs.DurationVar(&f.expiresIn, "expires-in", 0, "stop waiting after this long, like 4h")
	fs.StringVar(&f.expiresAt, "expires-at", "", "stop waiting at this time, like 2026-12-01T12:00:00Z")
	fs.StringVar(&f.minTop, "min-top-usd", "", "wait until at least this much, in USD, can be traded at the quoted prices")
	var rf ruleFlags
	rf.register(fs, true)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		ref, ok := parseRef(rest[0])
		if !ok {
			return usagef("deals arm takes a REF of %d characters, as opportunities shows it, and flags: not %q", refLen, rest[0])
		}
		o.ref = ref
		if rest, err = a.parse(fs, rest[1:]); err != nil {
			return err
		}
		if len(rest) > 0 {
			return usagef("deals arm takes one REF and flags, not also %q", rest[0])
		}
	}
	// With rules, the stop-loss and the max hold are of the exit rules and not
	// of the position, and no edge is waited for.
	terms, err := rf.armTerms(&o, &f)
	if err != nil {
		return err
	}
	if err := o.check(true); err != nil {
		return err
	}
	expiresAt, err := f.check(&o, terms != nil)
	if err != nil {
		return err
	}
	if err := a.needYesForJSON(o.yes); err != nil {
		return err
	}
	if o.ref != "" {
		if err := a.resolveRef(ctx, &o); err != nil {
			return err
		}
	}
	longCred, shortCred, err := a.pickCredentials(ctx, o)
	if err != nil {
		return err
	}

	// The preflight is asked without the max impact: a book that is thin now is
	// what the deal waits out, not a reason to refuse it.
	preflight := o.preflightRequest()
	preflight.MaxImpactPct = ""
	preRaw, serverNow, err := a.callAt(ctx, http.MethodPost, "/v1/positions/preflight-open", nil, preflight)
	if err != nil {
		return err
	}
	readAt := time.Now()
	var pre preflightResult
	if err := json.Unmarshal(preRaw, &pre); err != nil {
		return fmt.Errorf("read preflight reply: %w", err)
	}
	// deadline is when the deal expires, by the API's clock when -expires-in
	// gave a length of time.
	deadline := func() time.Time {
		if f.expiresIn > 0 {
			return serverNow.Add(time.Since(readAt) + f.expiresIn).UTC().Truncate(time.Second)
		}
		return expiresAt
	}
	guard := a.armGuardSummary(ctx, terms)
	var opp edge
	if terms == nil {
		opp = a.readEdge(ctx, o)
	}
	if !a.asJSON {
		var out bytes.Buffer
		pre.render(&out)
		fmt.Fprintf(&out, "  accounts  long %s; short %s\n", longCred, shortCred)
		if terms == nil {
			opp.render(&out, false)
			renderConditions(&out, o, f, opp, deadline())
		} else {
			terms.render(&out, o, deadline())
		}
		for _, line := range guard {
			fmt.Fprintf(&out, "  %s\n", line)
		}
		a.write(out.Bytes())
	}
	// result is what -json prints: what was read, and the deal if one was armed.
	result := func(deal json.RawMessage) error {
		if terms != nil {
			return a.emit(map[string]any{"preflight": preRaw, "deal": deal})
		}
		return a.emit(map[string]any{"preflight": preRaw, "opportunity": opp.raw(), "deal": deal})
	}
	if !pre.CanOpen {
		if a.asJSON {
			if err := result(nil); err != nil {
				return err
			}
			return errReported
		}
		return errors.New("the preflight refuses this open, so nothing was armed")
	}
	if !o.yes {
		question := fmt.Sprintf("Arm this deal on %s? position-manager opens it by itself, with real orders, when the conditions are met.", a.target)
		if terms != nil {
			question = fmt.Sprintf("Arm this deal on %s? position-manager enters and exits it by itself, with real orders, as its rules hold.", a.target)
		}
		if err := a.confirm(question); err != nil {
			return err
		}
	}

	req := o.createRequest(longCred.ID, shortCred.ID, edge{})
	req.Enter = EnterWhen
	req.ExpiresAt = deadline().Format(time.RFC3339)
	req.MinTopUSD = f.minTop
	if terms != nil {
		req.Entry, req.Exit = terms.entry, terms.exit
	}
	dealRaw, err := a.call(ctx, http.MethodPost, "/v1/deals", nil, req)
	if err != nil {
		return err
	}
	if a.asJSON {
		return result(dealRaw)
	}
	var d Deal
	if err := json.Unmarshal(dealRaw, &d); err != nil {
		return fmt.Errorf("read armed deal: %w", err)
	}
	until := "-"
	if d.ExpiresAt != nil {
		until = ts(*d.ExpiresAt)
	}
	if terms != nil {
		return a.armedByRules(dealRaw, d.ID, until)
	}
	a.printf("Armed deal %s on %s; it waits until %s. No order was sent.\nSee it with: %s\nCancel it with: %s\n",
		clean(d.ID), a.target, until, a.command("deals show "+clean(d.ID)), a.command("deals cancel "+clean(d.ID)))
	return nil
}

// renderConditions writes what the deal waits for, and whether the edge meets
// it now.
func renderConditions(out *bytes.Buffer, o openFlags, f armFlags, opp edge, deadline time.Time) {
	least, _ := o.minimum()
	name := "net APR after fees"
	if o.kind() == kindSpread {
		name = "net spread"
	}
	waits := []string{fmt.Sprintf("%s at least %s%%", name, least), "max impact " + o.limit() + "%"}
	if f.minTop != "" {
		waits = append(waits, "at least "+f.minTop+" USD at the quoted prices")
	}
	if o.maxOfferAge != nil {
		waits = append(waits, "quotes at most "+o.maxOfferAge.String()+" old")
	}
	fmt.Fprintf(out, "  waits for %s\n", strings.Join(waits, ", "))
	fmt.Fprintf(out, "  until     %s\n", ts(deadline))
	switch err := opp.meets(*least); {
	case err != nil:
		fmt.Fprintf(out, "  now       %s\n", clean(err.Error()))
	default:
		fmt.Fprintln(out, "  now       the edge meets the minimum, so it may open as soon as it is armed")
	}
}

// armGuardSummary says what would keep an armed deal from opening now, and with
// exit rules from closing. None of it refuses the arm: the deal waits. terms is
// nil for a deal that waits for an edge.
func (a *app) armGuardSummary(ctx context.Context, terms *armTerms) []string {
	g, _, err := a.readGuard(ctx)
	if err != nil {
		return []string{"order guard: could not be read (" + clean(err.Error()) + ")"}
	}
	var out []string
	if g.Listening != nil && !*g.Listening {
		out = append(out, "position-manager: not listening (stopped or still starting); nothing evaluates the deal until it runs")
	}
	if halted := g.halted(); halted != "" {
		out = append(out, "order guard: the deal waits until trading resumes: "+halted)
	}
	if paused := g.paused(); paused != "" {
		out = append(out, "order guard: "+paused+": nothing is armed until you resume it (gembo trading resume)")
	}
	switch {
	case g.Settings == nil:
		return append(out, "order guard: position-manager has not published its settings, so it is not known whether armed entry is on")
	case !g.Settings.Automatic[guardPathArmedEntry]:
		out = append(out, "order guard: armed entry is switched OFF: the deal waits, and sends nothing until it is switched on")
	}
	switch {
	case g.Settings.Mode != modeLive && g.Settings.Mode != modeDryRun:
		out = append(out, fmt.Sprintf("order guard: mode is %s: the deal waits", clean(g.Settings.Mode)))
	case g.Settings.Mode == modeDryRun:
		out = append(out, "order guard: mode is dry_run: the deal waits, and says what would have been sent")
	case len(g.MissingCaps) > 0:
		out = append(out, "order guard: caps are not set ("+clean(strings.Join(g.MissingCaps, ", "))+"): the deal waits")
	}
	exits := terms != nil && terms.exit != nil
	if exits && !g.Settings.Automatic[guardPathExitOrder] {
		out = append(out, exitSwitchedOff)
	}
	if len(out) == 0 {
		on := "armed entry on"
		if exits {
			on += ", exit orders on"
		}
		out = append(out, "order guard: mode live, not halted, your trading not paused, "+on)
	}
	return out
}
