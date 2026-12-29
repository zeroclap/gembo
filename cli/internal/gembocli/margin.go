package gembocli

// "positions add-margin" adds isolated margin to one leg (issue #144). There is
// no way to remove it: the order guard always refuses that. The API stores each
// transfer and says what became of it (issue #352).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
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
(USDT; USDC on Hyperliquid). Margin can only be added, and a leg on cross
margin takes none.

With -to-distance PCT, give no AMOUNT: the API works out the margin expected to
put the liquidation price PCT percent from the price. The question shows the
amount, where the liquidation price is expected to go and what the account held
free. It is an estimate from the venue's figures as last read, and what is sent
is the amount shown.

The API answers before the transfer is made, so without -wait the command says
only that it asked. position-manager sends the transfer once, reads the leg at
the venue, and records it as done, failed or unknown ("positions show" lists
them). With -wait the command follows it there: done exits 0, and failed and
unknown exit 1.

Unknown is a transfer that was sent and that the venue does not show: it may or
may not have been made. Nothing sends it again. Check the venue, and to add
after that, name it with -after-unknown.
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

// expectedText says what a preview expects of the transfer.
func expectedText(p MarginPreview) string {
	free := "what the account holds free is not known"
	if p.FreeBalance.Valid {
		free = fmt.Sprintf("the account held %s %s free", p.FreeBalance.Decimal, clean(p.Coin))
	}
	if !p.ExpectedDistancePct.Valid {
		return fmt.Sprintf("What it does to the liquidation price cannot be estimated (%s); %s.", clean(p.Unknown), free)
	}
	return fmt.Sprintf("Expected: the liquidation price goes to about %s, from %s%% away to %s%%; %s.",
		p.ExpectedLiquidationPrice.Decimal.Round(8), p.DistancePct.Decimal.StringFixed(1),
		p.ExpectedDistancePct.Decimal.StringFixed(1), free)
}

// marginTransfers lists a position's margin transfers, newest first.
func (a *app) marginTransfers(ctx context.Context, position string) ([]MarginTransfer, json.RawMessage, error) {
	raw, err := a.call(ctx, http.MethodGet, positionPath(position, "/margin-transfers"), nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("list margin transfers: %w", err)
	}
	var out []MarginTransfer
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("read margin transfers: %w", err)
	}
	return out, raw, nil
}

func (a *app) addMargin(ctx context.Context, args []string) error {
	const command = "positions add-margin"
	var c changeFlags
	var leg, afterUnknown, toDistance string
	fs := a.flags(command, "gembo positions add-margin -leg long|short [-yes] [-wait 5m] [-after-unknown TRANSFER] ID AMOUNT|-to-distance PCT", addMarginDescription)
	fs.StringVar(&leg, "leg", "", "the leg to add it to: long or short (required)")
	fs.StringVar(&toDistance, "to-distance", "", "instead of AMOUNT: add what is expected to put the liquidation price this many percent away")
	fs.StringVar(&afterUnknown, "after-unknown", "", "the ID of the leg's transfer that may or may not have been made, after you have checked the venue")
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
	var id string
	var amount decimal.Decimal
	estimate := url.Values{"leg": {leg}}
	if toDistance == "" {
		if id, amount, err = idAndNumber(command, "AMOUNT", rest); err != nil {
			return err
		}
		estimate.Set("amount", amount.String())
	} else {
		if len(rest) != 1 {
			return usagef("%s takes a position ID, and no AMOUNT with -to-distance", command)
		}
		id = strings.TrimSpace(rest[0])
		d, err := decimal.NewFromString(toDistance)
		if err != nil || !d.IsPositive() || !d.LessThan(decimal.NewFromInt(100)) {
			return usagef("-to-distance takes a percentage over 0 and under 100, not %q", toDistance)
		}
		estimate.Set("to_distance_pct", d.String())
	}
	if err := a.checkChange(c); err != nil {
		return err
	}

	p, err := a.fetchPosition(ctx, id)
	if err != nil {
		return err
	}
	now := legMargin(p, leg)
	// What it is expected to do, for the question; with -to-distance, how much.
	var expected MarginPreview
	if toDistance != "" || !c.yes {
		raw, err := a.call(ctx, http.MethodGet, positionPath(id, "/margin/preview"), estimate, nil)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &expected); err != nil {
			return fmt.Errorf("read the preview: %w", err)
		}
		if toDistance != "" {
			amount = expected.Amount
			if !amount.IsPositive() {
				return errors.New("the API named no amount, so nothing was asked for")
			}
		}
		if expected.OverFreeBalance {
			a.eprintf("gembo: the account held only %s %s free when it was last read\n", expected.FreeBalance.Decimal, clean(expected.Coin))
		}
	}
	// Like a close, and unlike an order that adds exposure, only the guard's
	// mode holds this back.
	held := a.heldByMode(ctx, "the margin")
	if held != "" {
		a.eprintf("gembo: %s\n", held)
	}
	if !c.yes {
		question := fmt.Sprintf("The %s leg of position %s, on %s: collateral %s, margin ratio %s, liquidation price %s.\n%s\nAdd %s %s of margin to it, on %s?",
			leg, clean(p.ID), clean(now.exchange), dec(now.collateral), dec(now.ratio), dec(now.liquidation), expectedText(expected),
			amount, marginCoin(now.exchange), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}

	coin := marginCoin(now.exchange)
	body := map[string]string{"leg": leg, "amount": amount.String()}
	if afterUnknown != "" {
		body["after_unknown"] = afterUnknown
	}
	raw, _, err := a.requestChange(ctx, id, "/margin", body)
	if err != nil {
		var refused *APIError
		if errors.As(err, &refused) && refused.Code == "margin_transfer_unknown" {
			a.eprintln("gembo: check the leg at the venue, then run this again with -after-unknown and the transfer's ID")
		}
		return err
	}
	var asked struct {
		Transfer MarginTransfer `json:"margin_transfer"`
	}
	if err := json.Unmarshal(raw, &asked); err != nil || asked.Transfer.ID == "" {
		return fmt.Errorf("the transfer was asked for, but the reply names none: see %s", a.command("positions show "+clean(id)))
	}
	where := fmt.Sprintf("the %s leg (%s) of position %s", leg, clean(now.exchange), clean(id))
	show := a.command("positions show " + clean(id))
	if c.wait == 0 {
		if a.asJSON {
			if err := a.emit(raw); err != nil {
				return err
			}
		} else {
			a.printf("Asked position-manager to add %s %s of margin to %s on %s (transfer %s). It is not added yet: see what became of it with: %s\n",
				amount, coin, where, a.target, clean(asked.Transfer.ID), show)
		}
		if held != "" {
			a.eprintf("gembo: %s: no margin will be added\n", held)
			return errReported
		}
		return nil
	}

	last := asked.Transfer
	w, err := a.follow(ctx, id, c.wait, a.marginMade(ctx, id, &last))
	if err != nil {
		return err
	}
	if a.asJSON {
		// The shape of the reply without -wait: the position, with the transfer.
		var out map[string]json.RawMessage
		if err := json.Unmarshal(w.raw, &out); err != nil {
			return fmt.Errorf("read position: %w", err)
		}
		if out["margin_transfer"], err = json.Marshal(last); err != nil {
			return fmt.Errorf("encode output: %w", err)
		}
		if err := a.emit(out); err != nil {
			return err
		}
	}
	if w.reached {
		if !a.asJSON {
			a.printf("Margin added to %s on %s: %s %s%s.\n", where, a.target, amount, coin, marginChange(last))
		}
		return nil
	}

	missed := fmt.Sprintf("On %s, margin of %s %s was not seen to reach %s: %s", a.target, amount, coin, where, clean(w.why))
	print := a.printf
	if a.asJSON {
		print = a.eprintf
	}
	print("%s\n", missed)
	if last.Error != "" {
		print("  error: %s\n", clean(last.Error))
	}
	switch last.State {
	case MarginTransferFailed:
	case MarginTransferUnknown:
		print("  check the leg at the venue; to add after that: %s\n",
			a.command(fmt.Sprintf("positions add-margin -leg %s -after-unknown %s %s %s", leg, clean(last.ID), clean(id), amount)))
	default:
		print("  transfer %s has not ended: see it before you add again: %s\n", clean(last.ID), show)
	}
	return errReported
}

// marginChange says what the venue's figures of the leg did, when the transfer
// holds them.
func marginChange(t MarginTransfer) string {
	if t.Before == nil || t.After == nil {
		return ""
	}
	return fmt.Sprintf("; liquidation price %s -> %s, collateral %s -> %s",
		dec(t.Before.LiquidationPrice), dec(t.After.LiquidationPrice), dec(t.Before.Collateral), dec(t.After.Collateral))
}

// marginMade waits for a transfer to end, keeping in last what was last read of
// it.
func (a *app) marginMade(ctx context.Context, position string, last *MarginTransfer) judge {
	return func(w *waited) (bool, string) {
		transfers, _, err := a.marginTransfers(ctx, position)
		if err != nil {
			w.pending = "the transfer could not be read: " + err.Error()
			return false, ""
		}
		i := slices.IndexFunc(transfers, func(t MarginTransfer) bool { return t.ID == last.ID })
		if i < 0 {
			w.pending = "the API does not list the transfer"
			return false, ""
		}
		*last = transfers[i]
		switch last.State {
		case MarginTransferDone:
			return true, ""
		case MarginTransferFailed:
			return false, "the transfer failed"
		case MarginTransferUnknown:
			return false, "it is not known whether the margin was added"
		}
		w.pending = "the transfer has not ended"
		return false, ""
	}
}
