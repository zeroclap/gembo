package gembocli

// "positions margin-close" switches on and off, for a position, the close of
// both its legs before a venue takes one of them (issue #379). It only stores the
// choice: position-manager alone closes, while its margin_close path is on.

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

const marginCloseDescription = `Show or set whether position-manager closes a position by itself before a venue
liquidates one of its legs. It is off for every position until you switch it on
here, and it sends real orders: both legs are closed at the market.

"on" closes both legs when either of them is at -trigger percent from
liquidation or nearer. With no -trigger, a position keeps the level it has, or
takes 8 (less in proportion above 2x leverage). With automatic margin top-up on
for the position too ("positions auto-margin"), the level has to be under its
trigger: a leg is topped up first.

The venue is read before anything is sent. It never closes one leg by itself: when
the other leg cannot be read or is gone, nothing is sent and you are told. A close
that did not go through is not sent again.

The server closes only while its order guard is live and its margin_close switch
is on ("gembo guard" shows both). The kill switch and the caps do not stop it: it
only reduces.
`

func (a *app) marginClose(ctx context.Context, args []string) error {
	const command = "positions margin-close"
	var trigger string
	var now, yes bool
	fs := a.flags(command, "gembo positions margin-close ID [on [-trigger PCT] [-now] [-yes] | off]", marginCloseDescription)
	fs.StringVar(&trigger, "trigger", "", "close both legs when one is this many percent from liquidation or nearer")
	fs.BoolVar(&now, "now", false, "switch it on although a leg is at the level already, so that the position is closed at once")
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
	if set != "on" && (trigger != "" || now) {
		return usagef("-trigger and -now go with \"on\"")
	}
	if d, err := decimal.NewFromString(trigger); trigger != "" && (err != nil || !d.IsPositive()) {
		return usagef("-trigger takes a positive percentage, not %q", trigger)
	}

	path := positionPath(id, "/margin/close")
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
		if held := a.closingHeld(ctx); held != "" {
			a.eprintf("gembo: %s\n", held)
		}
		if !yes {
			level := "at the level it has, or the default one"
			if trigger != "" {
				level = fmt.Sprintf("at %s%% from liquidation", clean(trigger))
			}
			question := fmt.Sprintf("Close both legs of position %s (%s on %s and %s) by itself when one of them is %s, with real orders, on %s?",
				clean(p.ID), clean(p.Symbol), clean(p.LongExchangeID), clean(p.ShortExchangeID), level, a.target)
			if err := a.confirm(question); err != nil {
				return err
			}
		}
		body := map[string]any{}
		if trigger != "" {
			body["close_pct"] = trigger
		}
		if now {
			body["accept_met"] = true
		}
		raw, err = a.call(ctx, http.MethodPut, path, nil, body)
		if err != nil {
			var refused *APIError
			if errors.As(err, &refused) && refused.Code == "close_met" {
				a.eprintln("gembo: to have the position closed at once, run this again with -now")
			}
			return err
		}
	}
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var settings MarginCloseSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return fmt.Errorf("read the closing in time: %w", err)
	}
	var out bytes.Buffer
	renderMarginClose(&out, id, settings)
	a.write(out.Bytes())
	return nil
}

// closingHeld says why the server would close nothing now, or "". What cannot be
// told is said on stderr as a warning: the choice is stored all the same.
func (a *app) closingHeld(ctx context.Context) string {
	g, _, err := a.readGuard(ctx)
	switch {
	case err != nil:
		a.eprintf("gembo: warning: the order guard could not be read (%s), so whether the position would be closed is unknown\n", clean(err.Error()))
	case g.Settings == nil:
		a.eprintln("gembo: warning: position-manager has not published its order guard settings, so whether the position would be closed is unknown")
	case g.Settings.Mode != modeLive:
		return fmt.Sprintf("the order guard mode is %s, so nothing is closed until it is live", clean(g.Settings.Mode))
	case !g.Settings.Automatic[guardPathMarginClose]:
		return "the server's margin_close switch is off, so nothing is closed until it is on"
	}
	return ""
}

func renderMarginClose(out *bytes.Buffer, id string, s MarginCloseSettings) {
	if !s.Enabled {
		fmt.Fprintf(out, "Position %s is not closed by itself before a liquidation.\n", clean(id))
		return
	}
	fmt.Fprintf(out, "Both legs of position %s are closed when one of them is %s%% from liquidation or nearer.\n",
		clean(id), s.ClosePct.Decimal)
}
