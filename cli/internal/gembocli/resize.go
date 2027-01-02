package gembocli

// "positions increase" and "positions reduce" change the size of an open position
// (issue #143).

import (
	"context"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// The actions of POST /v1/positions/{id}/size.
const (
	sizeIncrease = "increase"
	sizeReduce   = "reduce"
)

func resizeDescription(action string) string {
	orders := "an order on each leg that adds to it"
	if action == sizeReduce {
		orders = "a reduce-only order on each leg"
	}
	return fmt.Sprintf(`Ask position-manager to %s an open position by QTY, in the base asset, on
both legs: %s.

The API answers before any order is sent, so without -wait the command says only
that it asked. With -wait it follows the position until both legs have moved by
QTY, and exits 1 when the position records that the change failed, the order
guard's refusal included, or the time is up. When one leg fails,
position-manager tries to put the other back, and the legs can be left unequal:
the position's error, printed as it is, says whether they are.
`, action, orders)
}

// sizeGuard is what the order guard says of a size change: its mode, for the
// question, and why the change would be refused, "" when it would not be or that
// cannot be told. Only the mode holds a reduction back; a platform halt, the
// user's own pause and a cap that is not set hold back an increase too.
func (a *app) sizeGuard(ctx context.Context, action string) (state, held string) {
	g, _, err := a.readGuard(ctx)
	if err != nil {
		return "could not be read (" + clean(err.Error()) + ")", ""
	}
	state = "mode unknown, position-manager has not published its settings"
	if g.Settings != nil {
		state = "mode " + clean(g.Settings.Mode)
	}
	if g.KillSwitch.Halted {
		state += ", the platform HALTED"
	}
	if g.PausedAt != nil {
		state += ", your trading PAUSED"
	}
	increase := action == sizeIncrease
	switch {
	case g.Settings != nil && g.Settings.Mode != modeLive:
		held = modeHolds(g.Settings.Mode)
	case increase && g.stopped() != "":
		held = "this increase will be refused: " + g.stopped()
	case increase && len(g.MissingCaps) > 0:
		held = "caps are not set (" + clean(strings.Join(g.MissingCaps, ", ")) + "), so position-manager will refuse an increase"
	}
	return state, held
}

func (a *app) resize(ctx context.Context, action string, args []string) error {
	command := "positions " + action
	var c changeFlags
	fs := a.flags(command, "gembo "+command+" [-yes] [-wait 5m] ID QTY", resizeDescription(action))
	c.register(fs, "for both legs to have moved by QTY")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, qty, err := idAndNumber(command, "QTY", rest)
	if err != nil {
		return err
	}
	if err := a.checkChange(c); err != nil {
		return err
	}

	p, err := a.fetchPosition(ctx, id)
	if err != nil {
		return err
	}
	state, held := a.sizeGuard(ctx, action)
	if held != "" {
		a.eprintf("gembo: %s\n", held)
	}
	if !c.yes {
		question := fmt.Sprintf("Position %s: %s, %s; long %s holds %s, short %s holds %s. Order guard: %s.\n%s it by %s on each leg, on %s?",
			clean(p.ID), clean(p.Symbol), p.Status, clean(p.LongExchangeID), p.LongFilledBaseQty,
			clean(p.ShortExchangeID), p.ShortFilledBaseQty, state, capitalize(action), qty, a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}

	raw, before, err := a.requestChange(ctx, id, "/size", map[string]string{"action": action, "delta_base_qty": qty.String()})
	if err != nil {
		return err
	}
	if c.wait == 0 {
		if a.asJSON {
			if err := a.emit(raw); err != nil {
				return err
			}
		} else {
			a.printf("Asked position-manager to %s position %s by %s on %s. Nothing has changed yet; follow it with: %s\n",
				action, clean(id), qty, a.target, a.command("positions show "+clean(id)))
		}
		if held != "" {
			a.eprintf("gembo: %s: the size will not change\n", held)
			return errReported
		}
		return nil
	}

	delta := qty
	if action == sizeReduce {
		delta = qty.Neg()
	}
	w, err := a.follow(ctx, id, c.wait, sizeChanged(before, fmt.Sprintf(SizeChangeNote, action, qty), delta))
	if err != nil {
		return err
	}
	legs := fmt.Sprintf("long %s -> %s, short %s -> %s",
		before.LongFilledBaseQty, w.p.LongFilledBaseQty, before.ShortFilledBaseQty, w.p.ShortFilledBaseQty)
	return a.reportFollowed(w, before,
		fmt.Sprintf("Position %s %sd by %s on each leg, on %s: %s.", clean(id), action, qty, a.target, legs),
		fmt.Sprintf("On %s, position %s was not seen to %s by %s", a.target, clean(id), action, qty),
		legs)
}

// sizeChanged waits for both legs to have moved by delta from where they were.
func sizeChanged(before Position, what string, delta decimal.Decimal) judge {
	return func(w *waited) (bool, string) {
		switch p := w.p; {
		case recordedFailure(p, before, what):
			return false, "the change failed"
		case movedBy(before.LongFilledBaseQty, p.LongFilledBaseQty, delta) &&
			movedBy(before.ShortFilledBaseQty, p.ShortFilledBaseQty, delta):
			return true, ""
		case ended(p.Status):
			return false, "the position is " + string(p.Status)
		}
		w.pending = "its legs have not both moved"
		return false, ""
	}
}

// movedBy allows for the last digits: a quantity goes to the venue in contracts
// and comes back.
func movedBy(from, to, delta decimal.Decimal) bool {
	return to.Sub(from).Sub(delta).Abs().LessThanOrEqual(delta.Abs().Shift(-6))
}

func capitalize(word string) string {
	if word == "" {
		return ""
	}
	return strings.ToUpper(word[:1]) + word[1:]
}
