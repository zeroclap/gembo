package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// ---- topup -------------------------------------------------------------------

const (
	// topUpTrigger and topUpTarget are over the distance to liquidation of a leg
	// at testLeverage, which is about half its price, so that both legs are
	// topped up as soon as the position is opted in.
	topUpTrigger = "70"
	topUpTarget  = "75"
	// topUpSettle is how long a second top-up of a leg is waited for: longer than
	// the wait position-manager leaves after one.
	topUpSettle = 45 * time.Second
	// marginRead is how often the venues and Gembo are asked while a top-up is
	// waited for.
	marginRead = 3 * time.Second
)

// suiteTopUp tests automatic margin top-up (issue #377) on each venue of the
// run's pairs: a position at testLeverage, opted in at a trigger over the
// distance it has, is topped up by position-manager within the caps, which is
// read back at the venue itself.
func (r *runner) suiteTopUp(ctx context.Context) {
	tested := map[string]bool{}
	for _, pair := range r.pairs {
		if ctx.Err() != nil {
			return
		}
		if tested[pair[0]] && tested[pair[1]] {
			continue
		}
		r.topUp(ctx, pair)
		tested[pair[0]], tested[pair[1]] = true, true
	}
}

func (r *runner) topUp(ctx context.Context, pair Pair) {
	const label = "top up"
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)
	pos, ok := r.opened(ctx, SuiteTopUp, &p, label)
	if !ok {
		return
	}
	if r.step(SuiteTopUp, pair.String(), label+" switched on", func() (string, error) {
		return r.topUpOn(ctx, p, pos.ID)
	}) {
		r.step(SuiteTopUp, pair.String(), label+" switched off", func() (string, error) {
			return "", r.topUpOff(ctx, pos.ID)
		})
	}
	r.step(SuiteTopUp, pair.String(), label+" close", func() (string, error) {
		return "", r.closeAsAsked(ctx, pos.ID)
	})
	r.afterClose(ctx, SuiteTopUp, p, pos, label, 2, settleItem{})
}

// venueLegs reads both legs of a position at their venues.
func (r *runner) venueLegs(ctx context.Context, p plan) (map[string]base.ExchangePosition, error) {
	out := map[string]base.ExchangePosition{}
	for leg, venue := range map[string]string{"long": p.long, "short": p.short} {
		held, err := r.env.Venues.Open(ctx, venue)
		if err != nil {
			return nil, fmt.Errorf("%s: could not list the positions: %w", venue, err)
		}
		i := slices.IndexFunc(held, func(h base.ExchangePosition) bool {
			return h.Symbol == p.req.Symbol && string(h.Side) == leg
		})
		if i < 0 {
			return nil, fmt.Errorf("%s holds no %s leg of %s", venue, leg, p.req.Symbol)
		}
		out[leg] = held[i]
	}
	return out, nil
}

// topUpOn opts the position in and checks what follows: Gembo says why it will
// not without -now, then tops each leg up within the caps, and the venue shows
// the margin.
func (r *runner) topUpOn(ctx context.Context, p plan, id string) (string, error) {
	// The API judges the legs by the figures position-manager holds of them.
	err := r.until(ctx, r.t.Auto, marginRead, func() (bool, error) {
		pos, _, err := r.env.Gembo.Show(ctx, id)
		if err != nil {
			return false, err
		}
		return pos.LongLiquidationPrice.IsPositive() && pos.ShortLiquidationPrice.IsPositive(), nil
	})
	if err != nil {
		return "", fmt.Errorf("Gembo did not record a liquidation price of both legs: %w", err)
	}
	before, err := r.venueLegs(ctx, p)
	if err != nil {
		return "", err
	}
	req := AutoMarginRequest{Set: "on", TriggerPct: topUpTrigger, TargetPct: topUpTarget}
	var refused *APIError
	if _, err := r.env.Gembo.AutoMargin(ctx, id, req); !errors.As(err, &refused) || refused.Code != "trigger_met" {
		return "", fmt.Errorf("switching on legs that are under the trigger without -now was not refused as trigger_met: %v", err)
	}
	req.Now = true
	set, err := r.env.Gembo.AutoMargin(ctx, id, req)
	if err != nil {
		return "", fmt.Errorf("it could not be switched on: %w", err)
	}
	if !set.Enabled {
		return "", errors.New("gembo says it is off after switching it on")
	}
	var covered []string
	var notes []string
	for _, leg := range set.Legs {
		if leg.Covered {
			covered = append(covered, leg.Leg)
		} else {
			notes = append(notes, fmt.Sprintf("the %s leg on %s is not covered (%s)", leg.Leg, leg.ExchangeID, leg.Reason))
		}
	}
	if len(covered) == 0 {
		return "", fmt.Errorf("no leg is covered: %s", strings.Join(notes, "; "))
	}

	var transfers []domain.MarginTransfer
	err = r.until(ctx, r.t.Auto, marginRead, func() (bool, error) {
		var err error
		if transfers, err = r.env.Gembo.MarginTransfers(ctx, id); err != nil {
			return false, err
		}
		for _, leg := range covered {
			if !slices.ContainsFunc(transfers, func(m domain.MarginTransfer) bool {
				return m.Leg == leg && m.Source == domain.MarginByAutoTopUp && m.State == domain.MarginTransferDone
			}) {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return "", fmt.Errorf("not every leg was topped up: %w; %s", err, r.topUpHeld(ctx, id, transfers))
	}
	// A second one of a leg that is still under the trigger comes after a wait, and
	// the caps are checked with it.
	if err := r.clk.Sleep(ctx, topUpSettle); err != nil {
		return "", err
	}
	if transfers, err = r.env.Gembo.MarginTransfers(ctx, id); err != nil {
		return "", err
	}
	if err := r.checkTopUpCaps(transfers); err != nil {
		return "", err
	}
	after, err := r.venueLegs(ctx, p)
	if err != nil {
		return "", err
	}
	for _, leg := range covered {
		if !marginMoved(leg, before[leg], after[leg]) {
			return "", fmt.Errorf("the venue shows no margin added to the %s leg: liquidation %s then %s, collateral %s then %s",
				leg, before[leg].LiquidationPrice, after[leg].LiquidationPrice, before[leg].Collateral, after[leg].Collateral)
		}
		var total decimal.Decimal
		for _, m := range transfers {
			if m.Leg == leg && m.State == domain.MarginTransferDone {
				total = total.Add(m.Amount)
			}
		}
		notes = append(notes, fmt.Sprintf("%s %s: %s added, liquidation %s -> %s", p.venueOf(leg), leg, total,
			before[leg].LiquidationPrice, after[leg].LiquidationPrice))
	}
	if err := r.checkTopUpEvents(ctx, id, transfers); err != nil {
		return "", err
	}
	return strings.Join(notes, "; "), nil
}

// marginMoved reports whether the venue shows margin added to a leg: its
// liquidation price went away from the price, or its collateral grew.
func marginMoved(leg string, before, after base.ExchangePosition) bool {
	if before.LiquidationPrice.IsPositive() && after.LiquidationPrice.IsPositive() {
		if leg == "long" && after.LiquidationPrice.LessThan(before.LiquidationPrice) {
			return true
		}
		if leg == "short" && after.LiquidationPrice.GreaterThan(before.LiquidationPrice) {
			return true
		}
	}
	return before.Collateral.IsPositive() && after.Collateral.GreaterThan(before.Collateral)
}

// venueOf is the venue of a leg of the plan.
func (p plan) venueOf(leg string) string {
	if leg == "short" {
		return p.short
	}
	return p.long
}

// checkTopUpCaps checks that no automatic transfer is over the cap of one, and
// that what a leg and an account were given is within the day's caps.
func (r *runner) checkTopUpCaps(transfers []domain.MarginTransfer) error {
	legs, accounts := map[string]decimal.Decimal{}, map[string]decimal.Decimal{}
	for _, m := range transfers {
		if m.Source != domain.MarginByAutoTopUp {
			return fmt.Errorf("a transfer of %s on the %s leg was not made by itself", m.Amount, m.Leg)
		}
		if m.State == domain.MarginTransferUnknown {
			return fmt.Errorf("the transfer of %s on the %s leg at %s is unknown: check the venue", m.Amount, m.Leg, m.ExchangeID)
		}
		if m.State == domain.MarginTransferFailed {
			return fmt.Errorf("the transfer of %s on the %s leg at %s failed: %s", m.Amount, m.Leg, m.ExchangeID, m.Error)
		}
		if m.Amount.GreaterThan(r.topUpCaps.MaxTransfer) {
			return fmt.Errorf("a transfer of %s on the %s leg is over the cap of %s a transfer",
				m.Amount, m.Leg, r.topUpCaps.MaxTransfer)
		}
		legs[m.Leg] = legs[m.Leg].Add(m.Amount)
		accounts[m.CredentialID] = accounts[m.CredentialID].Add(m.Amount)
	}
	for leg, total := range legs {
		if total.GreaterThan(r.topUpCaps.MaxLegDay) {
			return fmt.Errorf("the %s leg was given %s, over the cap of %s a leg a day", leg, total, r.topUpCaps.MaxLegDay)
		}
	}
	for _, total := range accounts {
		if total.GreaterThan(r.topUpCaps.MaxAccountDay) {
			return fmt.Errorf("an account was given %s, over the cap of %s a day", total, r.topUpCaps.MaxAccountDay)
		}
	}
	return nil
}

// checkTopUpEvents checks that the deal tells each transfer that was made by
// itself, which is what the inbox is filled from.
func (r *runner) checkTopUpEvents(ctx context.Context, id string, transfers []domain.MarginTransfer) error {
	pos, _, err := r.env.Gembo.Show(ctx, id)
	if err != nil {
		return err
	}
	deal, err := r.env.Gembo.Deal(ctx, pos.DealID)
	if err != nil {
		return err
	}
	told := map[string]bool{}
	for _, e := range deal.Events {
		if e.Kind != domain.EventMarginDone {
			continue
		}
		var m domain.MarginEvent
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			return fmt.Errorf("read a margin event: %w", err)
		}
		if m.Auto {
			told[m.TransferID] = true
		}
	}
	for _, m := range transfers {
		if m.State == domain.MarginTransferDone && !told[m.ID] {
			return fmt.Errorf("the deal does not tell the transfer %s of %s on the %s leg", m.ID, m.Amount, m.Leg)
		}
	}
	return nil
}

// topUpHeld says what Gembo recorded of why a leg was given nothing.
func (r *runner) topUpHeld(ctx context.Context, id string, transfers []domain.MarginTransfer) string {
	said := []string{fmt.Sprintf("%d transfers", len(transfers))}
	pos, _, err := r.env.Gembo.Show(ctx, id)
	if err != nil {
		return said[0]
	}
	deal, err := r.env.Gembo.Deal(ctx, pos.DealID)
	if err != nil {
		return said[0]
	}
	for _, e := range deal.Events {
		var b domain.MarginBlockedEvent
		if e.Kind == domain.EventMarginBlocked && json.Unmarshal(e.Payload, &b) == nil {
			said = append(said, fmt.Sprintf("the %s leg was given nothing: %s", b.Leg, b.Reason))
		}
	}
	return strings.Join(said, "; ")
}

// topUpOff switches it off and checks that nothing more is sent.
func (r *runner) topUpOff(ctx context.Context, id string) error {
	set, err := r.env.Gembo.AutoMargin(ctx, id, AutoMarginRequest{Set: "off"})
	if err != nil {
		return err
	}
	if set.Enabled {
		return errors.New("gembo says it is still on after switching it off")
	}
	before, err := r.env.Gembo.MarginTransfers(ctx, id)
	if err != nil {
		return err
	}
	if err := r.clk.Sleep(ctx, topUpSettle); err != nil {
		return err
	}
	after, err := r.env.Gembo.MarginTransfers(ctx, id)
	if err != nil {
		return err
	}
	if len(after) != len(before) {
		return fmt.Errorf("%d more transfers were sent after it was switched off", len(after)-len(before))
	}
	return nil
}
