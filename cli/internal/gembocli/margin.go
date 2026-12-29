package gembocli

// "positions add-margin" adds isolated margin to one leg (issue #144). There is
// no way to remove it: the order guard always refuses that.

import (
	"context"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// marginCoin is the coin a venue's margin is in, for the words around an amount:
// Hyperliquid's contracts settle in USDC and every other venue's in USDT (issue
// #339). The amount sent is a number, so this decides nothing.
func marginCoin(exchangeID string) string {
	if exchangeID == "hyperliquid" {
		return "USDC"
	}
	return "USDT"
}

const addMarginDescription = `Ask position-manager to add isolated margin to one leg of an open position: for
a leg that is close to liquidation. AMOUNT is in the coin the leg settles in
(USDT; USDC on Hyperliquid). Margin can only be added.

The API answers before the transfer is made, so without -wait the command says
only that it asked. With -wait it follows the position until it records that the
transfer failed, which exits 1, or the leg's collateral as the venue reports it
has risen by at least half of AMOUNT (a venue may count unrealized P&L in it, so
it moves with the price as well). When neither happens in time it exits 1:
check the venue before you add again.
`

// marginLeg is what a position says of one of its legs' margin.
type marginLeg struct {
	exchange                       string
	collateral, ratio, liquidation decimal.Decimal
}

func legMargin(p Position, leg string) marginLeg {
	if leg == "short" {
		return marginLeg{p.ShortExchangeID, p.ShortCollateral, p.ShortMarginRatio, p.ShortLiquidationPrice}
	}
	return marginLeg{p.LongExchangeID, p.LongCollateral, p.LongMarginRatio, p.LongLiquidationPrice}
}

func (a *app) addMargin(ctx context.Context, args []string) error {
	const command = "positions add-margin"
	var c changeFlags
	var leg string
	fs := a.flags(command, "gembo positions add-margin -leg long|short [-yes] [-wait 5m] ID AMOUNT", addMarginDescription)
	fs.StringVar(&leg, "leg", "", "the leg to add it to: long or short (required)")
	c.register(fs, "to see it made or refused")
	// A negative amount would be read as a flag. Say what is wrong with it.
	for _, arg := range args {
		if d, err := decimal.NewFromString(arg); err == nil && d.IsNegative() {
			return usagef("AMOUNT must be a positive number, not %q: margin can only be added", arg)
		}
	}
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	leg = strings.ToLower(strings.TrimSpace(leg))
	if leg != "long" && leg != "short" {
		return usagef("-leg must be long or short")
	}
	id, amount, err := idAndNumber(command, "AMOUNT", rest)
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
	now := legMargin(p, leg)
	// Like a close, and unlike an order that adds exposure, only the guard's
	// mode holds this back.
	held := a.heldByMode(ctx, "the margin")
	if held != "" {
		a.eprintf("gembo: %s\n", held)
	}
	if !c.yes {
		question := fmt.Sprintf("The %s leg of position %s, on %s: collateral %s, margin ratio %s, liquidation price %s.\nAdd %s %s of margin to it, on %s?",
			leg, clean(p.ID), clean(now.exchange), dec(now.collateral), dec(now.ratio), dec(now.liquidation), amount, marginCoin(now.exchange), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}

	coin := marginCoin(now.exchange)
	raw, before, err := a.requestChange(ctx, id, "/margin", map[string]string{"leg": leg, "amount": amount.String()})
	if err != nil {
		return err
	}
	where := fmt.Sprintf("the %s leg (%s) of position %s", leg, clean(now.exchange), clean(id))
	if c.wait == 0 {
		if a.asJSON {
			if err := a.emit(raw); err != nil {
				return err
			}
		} else {
			a.printf("Asked position-manager to add %s %s of margin to %s on %s. It is not added yet: a failure is recorded on the position, and a success shows when the venue next reports the leg's collateral: %s\n",
				amount, coin, where, a.target, a.command("positions show "+clean(id)))
		}
		if held != "" {
			a.eprintf("gembo: %s: no margin will be added\n", held)
			return errReported
		}
		return nil
	}

	w, err := a.follow(ctx, id, c.wait, marginAdded(before, leg, fmt.Sprintf(MarginTransferNote, amount, leg), amount))
	if err != nil {
		return err
	}
	was, is := legMargin(before, leg).collateral, legMargin(w.p, leg).collateral
	collateral := fmt.Sprintf("collateral %s -> %s", dec(was), dec(is))
	details := []string{collateral}
	if !recordedFailure(w.p, before, fmt.Sprintf(MarginTransferNote, amount, leg)) {
		if was.IsZero() {
			details = append(details, "the position had no collateral reading from the venue, so a rise cannot be seen here")
		}
		details = append(details, "whether the margin was added is not known: check the venue before you add again")
	}
	return a.reportFollowed(w, before,
		fmt.Sprintf("Margin added to %s on %s: %s %s.", where, a.target, collateral, coin),
		fmt.Sprintf("On %s, margin of %s %s was not seen to reach %s", a.target, amount, coin, where),
		details...)
}

// marginAdded waits for the leg's collateral to rise. A smaller rise than half of
// what was added is taken for the price moving, not for the transfer.
func marginAdded(before Position, leg, what string, amount decimal.Decimal) judge {
	was := legMargin(before, leg).collateral
	return func(w *waited) (bool, string) {
		switch p := w.p; {
		case recordedFailure(p, before, what):
			return false, "the transfer failed"
		case was.IsPositive() && legMargin(p, leg).collateral.Sub(was).GreaterThanOrEqual(amount.Div(decimal.NewFromInt(2))):
			return true, ""
		case ended(p.Status):
			return false, "the position is " + string(p.Status)
		}
		w.pending = "the venue has not reported it"
		return false, ""
	}
}
