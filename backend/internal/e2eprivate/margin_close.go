package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zeroclap/gembo/internal/domain"
)

// ---- margin_close ------------------------------------------------------------

// closeTrigger is over the distance to liquidation of a leg at testLeverage,
// which is about half its price, so that a position is closed as soon as it is
// opted in. No market has to move.
const closeTrigger = "70"

// suiteMarginClose tests closing a pair before a venue takes one of its legs
// (issue #379) on each venue of the run's pairs: a position at testLeverage,
// opted in at a level over the distance it has, is closed by position-manager,
// both legs, under its own reason, which is read back at the venues.
func (r *runner) suiteMarginClose(ctx context.Context) {
	tested := map[string]bool{}
	for _, pair := range r.pairs {
		if ctx.Err() != nil {
			return
		}
		if tested[pair[0]] && tested[pair[1]] {
			continue
		}
		r.marginCloseCycle(ctx, pair)
		tested[pair[0]], tested[pair[1]] = true, true
	}
}

func (r *runner) marginCloseCycle(ctx context.Context, pair Pair) {
	const label = "margin close"
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)
	pos, ok := r.opened(ctx, SuiteMarginClose, &p, label)
	if !ok {
		return
	}
	if !r.step(SuiteMarginClose, pair.String(), label+" closes both legs", func() (string, error) {
		return r.closedInTime(ctx, pos.ID)
	}) {
		// What it did not close is closed as an operator would. One that is closing
		// already is left to the close that is under way.
		r.step(SuiteMarginClose, pair.String(), label+" close", func() (string, error) {
			if _, err := r.env.Gembo.MarginClose(ctx, pos.ID, MarginCloseRequest{Set: "off"}); err != nil {
				return "", fmt.Errorf("it could not be switched off: %w", err)
			}
			now, _, err := r.env.Gembo.Show(ctx, pos.ID)
			if err != nil || now.Status == domain.PositionStatusClosed {
				return "", err
			}
			return "", r.closeAsAsked(ctx, pos.ID)
		})
	}
	r.afterClose(ctx, SuiteMarginClose, p, pos, label, 2, settleItem{})
}

// closedInTime opts the position in and checks what follows: Gembo says why it
// will not without -now, then closes both legs under liquidation_risk, and the
// deal says what was seen.
func (r *runner) closedInTime(ctx context.Context, id string) (string, error) {
	// The API judges the legs by the figures position-manager holds of them. A
	// venue may state no liquidation price of one leg.
	err := r.until(ctx, r.t.Auto, marginRead, func() (bool, error) {
		pos, _, err := r.env.Gembo.Show(ctx, id)
		if err != nil {
			return false, err
		}
		return pos.LongLiquidationPrice.IsPositive() || pos.ShortLiquidationPrice.IsPositive(), nil
	})
	if err != nil {
		return "", fmt.Errorf("Gembo did not record a liquidation price of either leg: %w", err)
	}
	req := MarginCloseRequest{Set: "on", TriggerPct: closeTrigger}
	var refused *APIError
	if _, err := r.env.Gembo.MarginClose(ctx, id, req); !errors.As(err, &refused) || refused.Code != "close_met" {
		return "", fmt.Errorf("switching on a leg that is at its level without -now was not refused as close_met: %v", err)
	}
	req.Now = true
	set, err := r.env.Gembo.MarginClose(ctx, id, req)
	if err != nil {
		return "", fmt.Errorf("it could not be switched on: %w", err)
	}
	if !set.Enabled {
		return "", errors.New("gembo says it is off after switching it on")
	}
	final, err := r.waitStatus(ctx, id, domain.PositionStatusClosed, r.t.Auto)
	if err != nil {
		return "", fmt.Errorf("it was not closed: %w; %s", err, r.closeHeld(ctx, id))
	}
	if final.CloseReason != domain.CloseReasonLiquidationRisk {
		return "", fmt.Errorf("closed with reason %q, want %q", final.CloseReason, domain.CloseReasonLiquidationRisk)
	}
	return r.checkCloseTrigger(ctx, final.DealID)
}

// checkCloseTrigger checks that the deal says what the close was decided on, and
// returns it.
func (r *runner) checkCloseTrigger(ctx context.Context, dealID string) (string, error) {
	deal, err := r.env.Gembo.Deal(ctx, dealID)
	if err != nil {
		return "", err
	}
	for _, e := range deal.Events {
		if e.Kind != domain.EventCloseRequested {
			continue
		}
		var requested domain.CloseRequestedEvent
		if err := json.Unmarshal(e.Payload, &requested); err != nil {
			return "", fmt.Errorf("read the close request: %w", err)
		}
		if requested.Exit == nil || requested.Exit.Trigger == nil ||
			requested.Exit.Trigger.Rule != domain.TriggerLiquidationRisk {
			return "", errors.New("the deal does not say that the close was for liquidation risk")
		}
		t := requested.Exit.Trigger
		if t.Threshold.String() != closeTrigger || t.Observed.GreaterThan(t.Threshold) {
			return "", fmt.Errorf("the deal says it closed at %s%% against a level of %s%%, the level is %s%%",
				t.Observed, t.Threshold, closeTrigger)
		}
		return fmt.Sprintf("closed at %s%% from liquidation", t.Observed.Round(2)), nil
	}
	return "", errors.New("the deal does not tell that a close was asked for")
}

// closeHeld says what Gembo recorded of why the position was not closed.
func (r *runner) closeHeld(ctx context.Context, id string) string {
	const nothing = "the deal says nothing of why"
	pos, _, err := r.env.Gembo.Show(ctx, id)
	if err != nil {
		return nothing
	}
	deal, err := r.env.Gembo.Deal(ctx, pos.DealID)
	if err != nil {
		return nothing
	}
	said := nothing
	for _, e := range deal.Events {
		var b domain.MarginCloseBlockedEvent
		if e.Kind == domain.EventMarginCloseBlocked && json.Unmarshal(e.Payload, &b) == nil {
			said = fmt.Sprintf("the %s leg was due and nothing was closed: %s", b.Leg, b.Reason)
		}
	}
	return said
}
