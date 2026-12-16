package e2eprivate

// The armed suite (issue #216): armed entry, the path that opens a position with
// nobody asking.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// unreachableAPR is a net APR no market offers, so that a deal waits for it.
	unreachableAPR = "1000000"
	// anyAPR is below the net APR of every market, so that a deal that waits
	// for it is entered on the first evaluation that nothing else holds.
	anyAPR = "-1000000"
	// armedQuiet is how long a deal that must wait is watched: several of
	// position-manager's evaluations.
	armedQuiet = 10 * time.Second
	// armedFor is how long a deal of the run is armed. It is far longer than it
	// takes to trigger, and short, so that one a broken cancel leaves behind
	// does not outlive the run for long.
	armedFor = 5 * time.Minute
)

// ArmRequest is a deal to arm: the open, the least net APR it waits for, and for
// how long.
type ArmRequest struct {
	OpenRequest
	MinNetAPR decimal.Decimal
	ExpiresIn time.Duration
}

// suiteArmed arms two funding deals on the cheapest pair. One waits for an edge
// no market has: nothing may happen, and a cancel ends it. The other takes any
// edge: position-manager must open it by itself, and the run closes it.
func (r *runner) suiteArmed(ctx context.Context) {
	pair := r.pairs[0]
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)
	p.req.MaxImpact = decimal.RequireFromString(generousImpact)

	// The deal is entered on the opportunity as the worker lists it, so the
	// direction is the worker's, not one worked out here.
	listed := r.step(SuiteArmed, pair.String(), "armed: the pair is listed", func() (string, error) {
		return "", r.listedDirection(ctx, &p)
	})
	if !listed || ctx.Err() != nil {
		return
	}
	// A path that opens what it should wait on is not armed again.
	if r.armedWaits(ctx, p) && ctx.Err() == nil {
		r.armedEnters(ctx, p)
	}
}

// listedDirection sets the legs of p to those of the funding opportunity of its
// market and venues.
func (r *runner) listedDirection(ctx context.Context, p *plan) error {
	return r.until(ctx, r.t.Listening, r.t.Poll, func() (bool, error) {
		rows, err := r.env.Gembo.FundingOpportunities(ctx)
		if err != nil {
			return false, err
		}
		for _, a := range rows {
			long, short := a.Direction()
			if a.Symbol == p.req.Symbol && (long == p.long && short == p.short || long == p.short && short == p.long) {
				p.long, p.short = long, short
				p.req.Long, p.req.Short = long, short
				return true, nil
			}
		}
		return false, nil
	})
}

// arm arms a deal of p's open and notes it for the cleanup.
func (r *runner) arm(ctx context.Context, p plan, apr string) (domain.Deal, error) {
	d, err := r.env.Gembo.Arm(ctx, ArmRequest{
		OpenRequest: p.req, MinNetAPR: decimal.RequireFromString(apr), ExpiresIn: armedFor,
	})
	if d.ID != "" {
		// An order may be sent from here on with nobody asking.
		r.mayHold = true
		r.armed = append(r.armed, d.ID)
	}
	return d, err
}

// armedWaits checks that a deal whose edge is not met stays armed, opens nothing
// and is ended by a cancel.
func (r *runner) armedWaits(ctx context.Context, p plan) bool {
	return r.step(SuiteArmed, p.pair.String(), "armed: waits while the edge is not met", func() (string, error) {
		before, err := r.holdings(ctx, p.long, p.short)
		if err != nil {
			return "", err
		}
		d, err := r.arm(ctx, p, unreachableAPR)
		if err != nil {
			return "", fmt.Errorf("the deal was not armed: %w", err)
		}
		// Cancelled whatever the checks find, so that it can enter nothing later.
		cancelled := false
		defer func() {
			if !cancelled {
				_ = r.env.Gembo.CancelDeal(ctx, d.ID)
			}
		}()
		if err := r.clk.Sleep(ctx, armedQuiet); err != nil {
			return "", err
		}
		got, err := r.env.Gembo.Deal(ctx, d.ID)
		if err != nil {
			return "", err
		}
		if got.Deal.State != domain.DealStateArmed || got.Deal.PositionID != "" {
			return "", fmt.Errorf("the deal is %s with position %q, want it armed with none", got.Deal.State, got.Deal.PositionID)
		}
		if err := r.unchanged(ctx, before, p.long, p.short); err != nil {
			return "", err
		}
		if err := r.env.Gembo.CancelDeal(ctx, d.ID); err != nil {
			return "", fmt.Errorf("could not cancel: %w", err)
		}
		cancelled = true
		if got, err = r.env.Gembo.Deal(ctx, d.ID); err != nil {
			return "", err
		}
		if got.Deal.State != domain.DealStateCancelled {
			return "", fmt.Errorf("the cancelled deal is %s", got.Deal.State)
		}
		return "", nil
	})
}

// armedEnters arms a deal that any edge meets, waits for position-manager to
// enter and open it, checks it as any open position is checked, and closes it.
func (r *runner) armedEnters(ctx context.Context, p plan) {
	const label = "armed"
	var (
		dealID string
		pos    domain.Position
	)
	opened := r.step(SuiteArmed, p.pair.String(), label+" entry triggers and opens", func() (string, error) {
		d, err := r.arm(ctx, p, anyAPR)
		if err != nil {
			return "", fmt.Errorf("the deal was not armed: %w", err)
		}
		dealID = d.ID
		id, err := r.waitEntered(ctx, d.ID)
		if err != nil {
			// It must not enter later, under a step that does not expect it.
			if cerr := r.env.Gembo.CancelDeal(ctx, d.ID); cerr != nil {
				r.progress("%s: the deal could not be cancelled: %v", SuiteArmed, cerr)
			}
			return "", err
		}
		r.created = append(r.created, id)
		pos, err = r.waitStatus(ctx, id, domain.PositionStatusOpen, r.t.Open)
		return "", err
	})
	if !opened {
		// Whatever it opened is closed now rather than at the cleanup.
		if got, err := r.env.Gembo.Deal(ctx, dealID); err == nil && got.Deal.PositionID != "" {
			r.step(SuiteArmed, p.pair.String(), label+" close after a failed open", func() (string, error) {
				return "", r.closeAsAsked(ctx, got.Deal.PositionID)
			})
		}
		return
	}
	r.step(SuiteArmed, p.pair.String(), label+" legs at the venues", func() (string, error) {
		return "", r.checkLegs(ctx, p, pos)
	})
	r.step(SuiteArmed, p.pair.String(), label+" orders recorded", func() (string, error) {
		return "", r.checkOrders(ctx, p, pos.ID, 0, "")
	})
	r.step(SuiteArmed, p.pair.String(), label+" listed as open", func() (string, error) {
		return "", r.checkListed(ctx, pos.ID, domain.PositionStatusOpen, domain.PositionStatusClosed)
	})
	r.step(SuiteArmed, p.pair.String(), label+" close", func() (string, error) {
		return "", r.closeAsAsked(ctx, pos.ID)
	})
	r.afterClose(ctx, SuiteArmed, p, pos, label, 2, settleItem{})
	r.step(SuiteArmed, p.pair.String(), label+" deal recorded", func() (string, error) {
		return "", r.checkArmedDeal(ctx, dealID, pos)
	})
}

// waitEntered waits for an armed deal to have a position, and returns its ID. A
// deal that ends without one fails it, and so does the time running out, with
// what the deal says holds it.
func (r *runner) waitEntered(ctx context.Context, id string) (string, error) {
	var last domain.DealTrace
	err := r.until(ctx, r.t.Auto, r.t.Poll, func() (bool, error) {
		got, err := r.env.Gembo.Deal(ctx, id)
		if err != nil {
			return false, err
		}
		last = got
		switch {
		case got.Deal.PositionID != "":
			return true, nil
		case got.Deal.State != domain.DealStateArmed:
			return false, fmt.Errorf("the deal is %s with no position", got.Deal.State)
		}
		return false, nil
	})
	if errors.Is(err, errTimeout) {
		why := "it says nothing holds it"
		for _, e := range last.Events {
			var n domain.NotSentEvent
			switch {
			case e.Kind == domain.EventNotSent && json.Unmarshal(e.Payload, &n) == nil:
				why = fmt.Sprintf("%s: %s", n.Rule, clip(n.Detail))
			case e.Kind == domain.EventFeedHeld:
				why = "a position feed is not current"
			}
		}
		return "", fmt.Errorf("not entered after %s: %s", r.t.Auto, why)
	}
	return last.Deal.PositionID, err
}

// checkArmedDeal checks that the deal of an armed entry holds the offer it acted
// on, the arm by the operator, the entry by the strategy, and its end.
func (r *runner) checkArmedDeal(ctx context.Context, dealID string, pos domain.Position) error {
	if pos.DealID != dealID {
		return fmt.Errorf("the position names deal %q, want %q", pos.DealID, dealID)
	}
	got, err := r.env.Gembo.Deal(ctx, dealID)
	if err != nil {
		return err
	}
	deal := got.Deal
	offer := deal.OfferAtCreate
	if offer.Schema != domain.OfferSchemaV1 || offer.Absent != "" || offer.Version == "" {
		return fmt.Errorf("the deal holds no offer it acted on (schema %d, absent %q)", offer.Schema, offer.Absent)
	}
	if deal.State != domain.DealStateClosed {
		return fmt.Errorf("the deal is %s, want closed", deal.State)
	}
	var armed, triggered, closed bool
	for _, e := range got.Events {
		switch e.Kind {
		case domain.EventArmed:
			armed = e.Actor.Kind == domain.ActorOperator
		case domain.EventTriggered:
			var ev domain.TriggeredEvent
			if err := json.Unmarshal(e.Payload, &ev); err != nil {
				return fmt.Errorf("read the triggered event: %w", err)
			}
			if ev.OfferVersion != offer.Version {
				return fmt.Errorf("triggered on offer %q, the deal holds %q", ev.OfferVersion, offer.Version)
			}
			triggered = e.Actor.Kind == domain.ActorStrategy
		case domain.EventClosed:
			closed = true
		}
	}
	if !armed || !triggered || !closed {
		return fmt.Errorf("the deal lacks the operator's armed (%v), the strategy's triggered (%v) or a closed event (%v)",
			armed, triggered, closed)
	}
	return nil
}
