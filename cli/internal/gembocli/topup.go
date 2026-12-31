package gembocli

// "positions auto-margin" switches automatic margin top-up on and off for a
// position (issue #377). It only stores the choice: position-manager alone adds
// margin, within the server's caps, while its margin_topup path is on.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/shopspring/decimal"
)

// guardPathMarginTopUp is the name of automatic top-up among the automatic paths
// of the order guard.
const guardPathMarginTopUp = "margin_topup"

const autoMarginDescription = `Show or set whether position-manager adds margin by itself to a leg of this
position that gets close to liquidation. It is off for every position until you
switch it on here, and it sends real money: from the account's free balance to
the position, within the server's caps.

"on" tops a leg up when it is under -trigger percent from liquidation, to put it
back to -target percent. With neither, a position keeps the levels it has, or
takes 20 and 35 (less in proportion above 2x leverage). The amount is an
estimate from the venue's figures and can be less than the target needs when a
cap or the free balance holds it back.

The server adds margin only while its order guard is live, its margin_topup
switch is on and its caps are set ("gembo guard" shows them). Otherwise the
choice is stored, nothing is added, and you are told once a leg needs it. The
kill switch does not stop it: adding margin lowers the risk of a position that
is there already.

After a transfer that may or may not have been made, nothing more is added to
that leg until you have checked the venue and switched it on again, naming the
transfer with -after-unknown. A leg on cross margin takes no margin of its own.
`

// stringList is a flag that may be given more than once.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	if v = strings.TrimSpace(v); v != "" {
		*l = append(*l, v)
	}
	return nil
}

func (a *app) autoMargin(ctx context.Context, args []string) error {
	const command = "positions auto-margin"
	var trigger, target string
	var afterUnknown stringList
	var now, yes bool
	fs := a.flags(command, "gembo positions auto-margin ID [on [-trigger PCT] [-target PCT] [-now] [-after-unknown TRANSFER] [-yes] | off]", autoMarginDescription)
	fs.StringVar(&trigger, "trigger", "", "top a leg up when it is under this many percent from liquidation")
	fs.StringVar(&target, "target", "", "put it back to this many percent from liquidation")
	fs.BoolVar(&now, "now", false, "switch it on although a leg is under the trigger already, so that margin is added at once")
	fs.Var(&afterUnknown, "after-unknown", "the ID of a transfer that may or may not have been made, after you have checked the venue; may be repeated")
	fs.BoolVar(&yes, "yes", false, "go ahead without the question")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(rest) < 1 || len(rest) > 2 {
		return usagef("%s takes a position ID, and \"on\" or \"off\" to change it", command)
	}
	id, set := strings.TrimSpace(rest[0]), ""
	if len(rest) == 2 {
		set = strings.ToLower(strings.TrimSpace(rest[1]))
		if set != "on" && set != "off" {
			return usagef("%s takes \"on\" or \"off\" after the ID, not %q", command, rest[1])
		}
	}
	if set != "on" && (trigger != "" || target != "" || now || len(afterUnknown) > 0) {
		return usagef("-trigger, -target, -now and -after-unknown go with \"on\"")
	}
	for flag, value := range map[string]string{"trigger": trigger, "target": target} {
		if d, err := decimal.NewFromString(value); value != "" && (err != nil || !d.IsPositive()) {
			return usagef("-%s takes a positive percentage, not %q", flag, value)
		}
	}

	path := positionPath(id, "/margin/auto")
	var raw json.RawMessage
	switch set {
	case "":
		raw, err = a.call(ctx, http.MethodGet, path, nil, nil)
	case "off":
		raw, err = a.call(ctx, http.MethodDelete, path, nil, nil)
	case "on":
		if err := a.needYesForJSON(yes); err != nil {
			return err
		}
		p, err := a.fetchPosition(ctx, id)
		if err != nil {
			return err
		}
		held := a.topUpHeld(ctx)
		if held != "" {
			a.eprintf("gembo: %s\n", held)
		}
		if !yes {
			levels := "at the levels it has, or the default ones"
			if trigger != "" || target != "" {
				levels = fmt.Sprintf("under %s%% from liquidation, to %s%%", orDash(clean(trigger)), orDash(clean(target)))
			}
			question := fmt.Sprintf("Add margin by itself to position %s (%s on %s and %s), %s, with real money from the accounts, within the server's caps, on %s?",
				clean(p.ID), clean(p.Symbol), clean(p.LongExchangeID), clean(p.ShortExchangeID), levels, a.target)
			if err := a.confirm(question); err != nil {
				return err
			}
		}
		body := map[string]any{}
		if trigger != "" {
			body["trigger_pct"] = trigger
		}
		if target != "" {
			body["target_pct"] = target
		}
		if len(afterUnknown) > 0 {
			body["after_unknown"] = []string(afterUnknown)
		}
		if now {
			body["accept_met"] = true
		}
		raw, err = a.call(ctx, http.MethodPut, path, nil, body)
		if err != nil {
			a.explainTopUpRefusal(err)
			return err
		}
	}
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var settings MarginTopUpSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return fmt.Errorf("read the automatic top-up: %w", err)
	}
	var out bytes.Buffer
	renderAutoMargin(&out, id, settings)
	a.write(out.Bytes())
	return nil
}

// explainTopUpRefusal says what to do about a refusal of "on" that can be
// overridden.
func (a *app) explainTopUpRefusal(err error) {
	var refused *APIError
	if !errors.As(err, &refused) {
		return
	}
	switch refused.Code {
	case "trigger_met":
		a.eprintln("gembo: to have margin added at once, run this again with -now")
	case "margin_transfer_unknown":
		a.eprintln("gembo: check the leg at the venue, then run this again with -after-unknown and the transfer's ID")
	}
}

// topUpHeld says why the server would add no margin now, or "". What cannot be
// told is said on stderr as a warning: the choice is stored all the same.
func (a *app) topUpHeld(ctx context.Context) string {
	g, _, err := a.readGuard(ctx)
	switch {
	case err != nil:
		a.eprintf("gembo: warning: the order guard could not be read (%s), so whether margin would be added is unknown\n", clean(err.Error()))
	case g.Settings == nil:
		a.eprintln("gembo: warning: position-manager has not published its order guard settings, so whether margin would be added is unknown")
	case g.Settings.Mode != modeLive:
		return fmt.Sprintf("the order guard mode is %s, so no margin is added until it is live", clean(g.Settings.Mode))
	case !g.Settings.Automatic[guardPathMarginTopUp]:
		return "the server's margin_topup switch is off, so no margin is added until it is on"
	case !g.Settings.Caps.MarginTopUp.set():
		return "the server has no caps for automatic top-ups, so no margin is added until they are set"
	}
	return ""
}

func renderAutoMargin(out *bytes.Buffer, id string, s MarginTopUpSettings) {
	if !s.Enabled {
		fmt.Fprintf(out, "Margin is not added by itself to position %s.\n", clean(id))
	} else {
		fmt.Fprintf(out, "Margin is added by itself to position %s: to a leg under %s%% from liquidation, to put it back to %s%%.\n",
			clean(id), s.TriggerPct.Decimal, s.TargetPct.Decimal)
	}
	for _, leg := range s.Legs {
		what := "takes margin of its own"
		switch {
		case !leg.Covered && leg.Why != "":
			what = "not covered: " + clean(leg.Why)
		case !leg.Covered:
			what = "not covered: it holds nothing"
		case leg.Why != "":
			what = "was given nothing when it needed margin: " + clean(leg.Why)
		}
		fmt.Fprintf(out, "  %-5s %-12s %s\n", clean(leg.Leg), clean(leg.ExchangeID), what)
	}
}
