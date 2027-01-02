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
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	// venueReadLag is how long a venue's position list is given to show a close or
	// an open that has just been confirmed.
	venueReadLag = 30 * time.Second
	// maxHold is the longest the spread monitor test holds a position: its
	// backstop, because a target cannot be forced.
	maxHold = 45 * time.Second
	// spreadMargin is how far, in percentage points of the exit spread, the
	// monitor test puts its target below and its stop above the spread it sees: so
	// close that noise may meet one within the wait, never so close that the API
	// refuses it as already met.
	spreadMargin = "0.02"
	// farMargin is the margin of the positions that must not be closed by the
	// monitor: a full point of spread.
	farMargin = "1"
	// capMultiple makes an order that no cap of the ci profile allows.
	capMultiple = 3
	// generousImpact is a max impact, in percent, far above what an order of this
	// size costs in a market that passed the depth rule: a position opened with
	// it has both books read before its orders, so that the run can set what they
	// predicted beside what filled (issue #177).
	generousImpact = "1"
	// tinyImpact is below half the bid-ask width of any market, so no open is
	// within it.
	tinyImpact = "0.0000001"
	// feeSanityPct bounds the fees of a leg, in percent of its order's value: far
	// above any venue's taker fee for an open and a close, so that only a wrong
	// unit or a wrong sign is caught.
	feeSanityPct = "1"
)

// plan is one position to open: where, how, and what it is expected to do.
type plan struct {
	pair        Pair
	cand        Candidate
	strategy    domain.ArbitrageType
	long, short string
	req         OpenRequest
	// units is how many times the candidate's quantity the position holds, when
	// it is entered in chunks (issue #362); zero is once.
	units int
	// refresh recomputes a request's spread thresholds from the quotes of now;
	// nil for a position that has none. It is given the request to write to,
	// because a plan is passed on by value.
	refresh func(ctx context.Context, req *OpenRequest) error
}

// settleItem is a closed position whose P&L and ledger verdict are checked at the
// end, when the venues have had time to list what they did.
type settleItem struct {
	suite, pair, label string
	id                 string
	plan               plan
	// funding is that a settlement was held through, so that funding is expected
	// in the P&L.
	funding bool
	// behindBack is that one leg was closed at the venue, not by Gembo.
	behindBack bool
}

// times is how many times the candidate's quantity the position holds.
func (p plan) times() decimal.Decimal { return decimal.NewFromInt(int64(max(p.units, 1))) }

// baseQty is what each leg of the position holds, in base units.
func (p plan) baseQty() decimal.Decimal { return p.cand.BaseQty.Mul(p.times()) }

func (r *runner) newPlan(pair Pair, strategy domain.ArbitrageType) plan {
	c := r.chosen[pair]
	long, short := c.Direction(strategy)
	p := plan{
		pair: pair, cand: c, strategy: strategy,
		long: long.Market.ExchangeID, short: short.Market.ExchangeID,
	}
	p.req = OpenRequest{
		Symbol: c.Symbol, Long: p.long, Short: p.short,
		Quantity: c.BaseQty, Leverage: testLeverage,
	}
	return p
}

// spreadPlan is a spread position whose target is below the exit spread of now by
// targetMargin and whose stop is above it by stopMargin.
func (r *runner) spreadPlan(ctx context.Context, pair Pair, targetMargin, stopMargin string, hold time.Duration) (plan, error) {
	p := r.newPlan(pair, domain.ArbitrageTypeSpread)
	tm, sm := decimal.RequireFromString(targetMargin), decimal.RequireFromString(stopMargin)
	p.refresh = func(ctx context.Context, req *OpenRequest) error {
		snap, err := r.env.Market.Snapshot(ctx, []string{req.Long, req.Short})
		if err != nil {
			return fmt.Errorf("could not read the quotes: %w", err)
		}
		lv, sv := snap.View(req.Long, req.Symbol), snap.View(req.Short, req.Symbol)
		if lv == nil || sv == nil || !lv.Ticker.Usable || !sv.Ticker.Usable {
			return errors.New("the market has no usable quote on both venues")
		}
		exit := exitSpread(lv.Ticker.Ticker, sv.Ticker.Ticker)
		req.Target, req.StopLoss, req.MaxHold = exit.Sub(tm), exit.Add(sm), hold
		return nil
	}
	if err := p.refresh(ctx, &p.req); err != nil {
		return p, err
	}
	return p, nil
}

// exitSpread is the spread a position can be closed at: short ask less long bid,
// over their midpoint, in percent. It is what the API and the spread monitor read
// the thresholds against (domain.ExitSpreadPct), here from the served quotes.
func exitSpread(long, short domain.Ticker) decimal.Decimal {
	m := short.Ask.Add(long.Bid).Div(decimal.NewFromInt(2))
	if !m.IsPositive() {
		return decimal.Zero
	}
	return short.Ask.Sub(long.Bid).Div(m).Mul(decimal.NewFromInt(100))
}

// ---- open_close --------------------------------------------------------------

// suiteOpenClose opens and closes, with gembo, one funding and one spread
// position on every chosen pair: the whole path of an operator, with the venues
// asked what they hold at each point.
func (r *runner) suiteOpenClose(ctx context.Context) {
	for _, pair := range r.pairs {
		if ctx.Err() != nil {
			return
		}
		// The funding position is opened with a max impact and the spread one
		// without, so that both ways of opening are run.
		funding := r.newPlan(pair, domain.ArbitrageTypeFunding)
		funding.req.MaxImpact = decimal.RequireFromString(generousImpact)
		r.step(SuiteOpenClose, pair.String(), "preflight agrees", func() (string, error) {
			pf, err := r.env.Gembo.Preflight(ctx, funding.req)
			if err != nil {
				return "", fmt.Errorf("preflight failed: %w", err)
			}
			if !pf.CanOpen {
				return "", fmt.Errorf("the preflight says the size this run chose cannot be opened: %s", strings.Join(pf.Problems, "; "))
			}
			return "", nil
		})
		r.openCloseCycle(ctx, SuiteOpenClose, funding, "funding")

		// Thresholds a full point from the spread: the monitor must leave it alone
		// for the seconds it is held, so the run's close is the one that ends it.
		sp, err := r.spreadPlan(ctx, pair, farMargin, farMargin, 0)
		if err != nil {
			r.step(SuiteOpenClose, pair.String(), "spread thresholds", func() (string, error) { return "", err })
			continue
		}
		r.openCloseCycle(ctx, SuiteOpenClose, sp, "spread")
	}
}

// openCloseCycle opens a position, checks it, closes it and checks what is left.
// What the P&L and the ledgers say is checked at the end.
func (r *runner) openCloseCycle(ctx context.Context, suite string, p plan, label string) {
	pos, ok := r.opened(ctx, suite, &p, label)
	if !ok {
		return
	}
	r.step(suite, p.pair.String(), label+" close", func() (string, error) {
		return "", r.closeAsAsked(ctx, pos.ID)
	})
	r.afterClose(ctx, suite, p, pos, label, 2, settleItem{})
	// Read after the close: no order is sent for this (issue #210).
	r.step(suite, p.pair.String(), label+" deal recorded", func() (string, error) {
		return r.checkDeal(ctx, pos)
	})
}

// checkDeal reads the deal of a position this run opened and closed, and checks
// that it holds the offer gembo sent, the operator's close and the end the
// position had.
func (r *runner) checkDeal(ctx context.Context, pos domain.Position) (string, error) {
	if pos.DealID == "" {
		return "", errors.New("the position names no deal")
	}
	got, err := r.env.Gembo.Deal(ctx, pos.DealID)
	if err != nil {
		return "", err
	}
	deal := got.Deal
	offer := deal.OfferAtCreate
	if offer.Schema != domain.OfferSchemaV1 {
		return "", fmt.Errorf("the offer is of schema %d, want the typed one", offer.Schema)
	}
	sent, shown := r.env.Gembo.OfferSent(pos.ID), offer.Version
	if deal.OfferShown != nil {
		shown = deal.OfferShown.Version
	}
	note := "no opportunity was listed: the offer is " + string(offer.Absent)
	if sent != "" {
		if shown != sent {
			return "", fmt.Errorf("the deal holds offer version %q as shown, gembo sent %q", shown, sent)
		}
		note = "offer " + sent + " accepted"
	}
	if deal.State != domain.DealStateClosed || deal.EndReason != string(domain.CloseReasonNormal) {
		return "", fmt.Errorf("the deal is %s, ended for %q; want closed for %q", deal.State, deal.EndReason, domain.CloseReasonNormal)
	}
	var requested, closed bool
	for _, e := range got.Events {
		switch e.Kind {
		case domain.EventCloseRequested:
			requested = requested || e.Actor.Kind == domain.ActorOperator
		case domain.EventClosed:
			var p domain.ClosedEvent
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				return "", fmt.Errorf("read the closed event: %w", err)
			}
			if p.CloseReason != domain.CloseReasonNormal {
				return "", fmt.Errorf("the closed event says %q, the venues were closed by the operator's request", p.CloseReason)
			}
			closed = true
		}
	}
	if !requested || !closed {
		return "", fmt.Errorf("the deal lacks the operator's close_requested (%v) or a closed event (%v)", requested, closed)
	}
	return note, nil
}

// closeAsAsked closes a position with gembo, waits until it is closed and checks
// that it says it was closed because someone asked.
func (r *runner) closeAsAsked(ctx context.Context, id string) error {
	if err := r.env.Gembo.Close(ctx, id); err != nil {
		return fmt.Errorf("the close was not taken: %w", err)
	}
	final, err := r.waitStatus(ctx, id, domain.PositionStatusClosed, r.t.Close)
	if err != nil {
		return err
	}
	if final.CloseReason != domain.CloseReasonNormal {
		return fmt.Errorf("closed with reason %q, want %q", final.CloseReason, domain.CloseReasonNormal)
	}
	return nil
}

// opened creates a position, waits for it to open and checks both legs at the
// venues and the orders behind them. It reports whether the position opened; a
// check that fails after that does not stop the caller from closing it.
func (r *runner) opened(ctx context.Context, suite string, p *plan, label string) (domain.Position, bool) {
	var pos domain.Position
	ok := r.step(suite, p.pair.String(), label+" open", func() (string, error) {
		var err error
		pos, err = r.openOnce(ctx, p)
		return "", err
	})
	if !ok {
		return pos, false
	}
	r.step(suite, p.pair.String(), label+" legs at the venues", func() (string, error) {
		return "", r.checkLegs(ctx, *p, pos)
	})
	r.step(suite, p.pair.String(), label+" orders recorded", func() (string, error) {
		return "", r.checkOrders(ctx, *p, pos.ID, 0, "")
	})
	r.step(suite, p.pair.String(), label+" listed as open", func() (string, error) {
		return "", r.checkListed(ctx, pos.ID, domain.PositionStatusOpen, domain.PositionStatusClosed)
	})
	return pos, true
}

// checkListed checks that `gembo positions list` has a position under the status
// it should have, and not under one it should not.
func (r *runner) checkListed(ctx context.Context, id string, under, notUnder domain.PositionStatus) error {
	for _, want := range []struct {
		status domain.PositionStatus
		listed bool
	}{{under, true}, {notUnder, false}} {
		list, err := r.env.Gembo.List(ctx, want.status)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(list, func(p domain.Position) bool { return p.ID == id })
		switch {
		case want.listed && i < 0:
			return fmt.Errorf("the position is not in the list of %s positions", want.status)
		case want.listed && list[i].Status != want.status:
			return fmt.Errorf("the list of %s positions has it as %s", want.status, list[i].Status)
		case !want.listed && i >= 0:
			return fmt.Errorf("the position is also in the list of %s positions", want.status)
		}
	}
	return nil
}

// openOnce asks for the open and waits for the position to open.
func (r *runner) openOnce(ctx context.Context, p *plan) (domain.Position, error) {
	created, err := r.openUntilStored(ctx, p)
	if err != nil {
		return created, err
	}
	return r.waitStatus(ctx, created.ID, domain.PositionStatusOpen, r.t.Open)
}

// checkLegs asks each venue what its account holds and compares it with the
// position: the long on the long venue and the short on the short one, each the
// size that was sent. It does not trust Gembo's own record for this.
func (r *runner) checkLegs(ctx context.Context, p plan, pos domain.Position) error {
	var problems []string
	for _, leg := range []struct {
		name, venue string
		side        domain.PositionSide
	}{
		{"long", p.long, domain.PositionSideLong},
		{"short", p.short, domain.PositionSideShort},
	} {
		held, err := r.env.Venues.Open(ctx, leg.venue)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: could not list the positions: %v", leg.venue, err))
			continue
		}
		want := p.cand.Contracts[leg.venue].Mul(p.times())
		found := false
		for _, h := range held {
			if h.Symbol != p.req.Symbol {
				problems = append(problems, fmt.Sprintf("%s holds %s, which this run did not open", leg.venue, h.Symbol))
				continue
			}
			if h.Side != leg.side {
				problems = append(problems, fmt.Sprintf("%s holds the %s side, want %s", leg.venue, h.Side, leg.side))
				continue
			}
			found = true
			if !near(h.Contracts, want) {
				problems = append(problems, fmt.Sprintf("%s %s leg is %s contracts, want %s", leg.venue, leg.name, h.Contracts, want))
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("%s holds no %s leg of %s", leg.venue, leg.name, p.req.Symbol))
		}
	}
	// The API's record of the same.
	if pos.LongExchangeID != p.long || pos.ShortExchangeID != p.short {
		problems = append(problems, fmt.Sprintf("the position has %s long and %s short, want %s and %s",
			pos.LongExchangeID, pos.ShortExchangeID, p.long, p.short))
	}
	if !near(pos.LongFilledBaseQty, p.baseQty()) || !near(pos.ShortFilledBaseQty, p.baseQty()) {
		problems = append(problems, fmt.Sprintf("filled %s long and %s short, want %s of the base asset on both",
			pos.LongFilledBaseQty, pos.ShortFilledBaseQty, p.baseQty()))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// checkOrders checks that every order of the position was sent and has the
// venue's own ID, so that its fills can be collected, and that there are as many
// of each action as there should be. closeVenue, when set, is the only venue a
// close was sent to.
func (r *runner) checkOrders(ctx context.Context, p plan, id string, closes int, closeVenue string) error {
	_, orders, err := r.env.Gembo.Show(ctx, id)
	if err != nil {
		return fmt.Errorf("could not read the orders: %w", err)
	}
	var opens, closed int
	var problems []string
	for _, o := range orders {
		if o.ExchangeOrderID == "" {
			problems = append(problems, fmt.Sprintf("%s %s order on %s has no venue order ID", o.Action, o.Leg, o.ExchangeID))
		}
		// The record holds the venue's status, in which "closed" is filled
		// (domain.ExchangeOrder.Status).
		if o.Status != "closed" {
			problems = append(problems, fmt.Sprintf("%s %s order on %s is %q, want %q (filled)", o.Action, o.Leg, o.ExchangeID, o.Status, "closed"))
		}
		switch o.Action {
		case "open":
			opens++
			want := p.long
			if o.Leg == "short" {
				want = p.short
			}
			if o.ExchangeID != want {
				problems = append(problems, fmt.Sprintf("the %s open went to %s, want %s", o.Leg, o.ExchangeID, want))
			}
		case "close":
			closed++
			if closeVenue != "" && o.ExchangeID != closeVenue {
				problems = append(problems, fmt.Sprintf("a close went to %s, only %s was left to close", o.ExchangeID, closeVenue))
			}
		}
	}
	if want := 2 * max(p.units, 1); opens != want {
		problems = append(problems, fmt.Sprintf("%d open orders, want %d", opens, want))
	}
	if closed != closes {
		problems = append(problems, fmt.Sprintf("%d close orders, want %d", closed, closes))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// afterClose checks that both accounts are flat and that the position has its
// close orders, then hands the position to the end-of-run checks.
func (r *runner) afterClose(ctx context.Context, suite string, p plan, pos domain.Position, label string, closes int, item settleItem) {
	r.step(suite, p.pair.String(), label+" accounts flat", func() (string, error) {
		return "", r.expectFlat(ctx, p.long, p.short)
	})
	r.step(suite, p.pair.String(), label+" close orders recorded", func() (string, error) {
		closeVenue := ""
		if closes == 1 {
			closeVenue = item.survivor(p)
		}
		return "", r.checkOrders(ctx, p, pos.ID, closes, closeVenue)
	})
	r.step(suite, p.pair.String(), label+" listed as closed", func() (string, error) {
		return "", r.checkListed(ctx, pos.ID, domain.PositionStatusClosed, domain.PositionStatusOpen)
	})
	item.suite, item.pair, item.label, item.id, item.plan = suite, p.pair.String(), label, pos.ID, p
	r.settle = append(r.settle, item)
	// position-manager records both balances a few seconds after a close. The
	// next position waits for that: the equity check at the end compares two such
	// records, and can only judge ones made with no position open.
	_ = r.clk.Sleep(ctx, r.t.Snapshot)
}

// survivor is the venue of the leg that Gembo closed after the other was closed
// at the venue.
func (s settleItem) survivor(p plan) string {
	if s.behindBack {
		return p.short
	}
	return ""
}

// expectFlat polls each venue's positions until none is held, for as long as a
// venue is given to show a close.
func (r *runner) expectFlat(ctx context.Context, venues ...string) error {
	var left map[string]int
	err := r.until(ctx, venueReadLag, r.t.Poll, func() (bool, error) {
		left = map[string]int{}
		for _, v := range venues {
			held, err := r.env.Venues.Open(ctx, v)
			if err != nil {
				return false, fmt.Errorf("%s: could not list the positions: %w", v, err)
			}
			if len(held) > 0 {
				left[v] = len(held)
			}
		}
		return len(left) == 0, nil
	})
	if errors.Is(err, errTimeout) {
		var parts []string
		for _, v := range venues {
			if n := left[v]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s still holds %d position(s)", v, n))
			}
		}
		return errors.New(strings.Join(parts, "; "))
	}
	return err
}

// ---- auto_paths --------------------------------------------------------------

// suiteAutoPaths tests the two paths that send orders without anyone asking:
// the reactor that closes the other leg when one is gone, and the spread monitor.
// Both run on the cheapest pair only.
func (r *runner) suiteAutoPaths(ctx context.Context) {
	pair := r.pairs[0]
	r.autoClose(ctx, pair)
	if ctx.Err() == nil {
		r.spreadMonitor(ctx, pair)
	}
}

// autoClose closes one leg at the venue, past Gembo, and waits for position-manager
// to see it and close the other.
func (r *runner) autoClose(ctx context.Context, pair Pair) {
	const label = "auto close"
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)
	pos, ok := r.opened(ctx, SuiteAutoPaths, &p, label)
	if !ok {
		return
	}
	gone := r.step(SuiteAutoPaths, pair.String(), label+" leg closed at the venue", func() (string, error) {
		if err := r.env.Venues.CloseAt(ctx, p.long, p.req.Symbol); err != nil {
			return "", fmt.Errorf("could not close the %s leg at %s: %w", "long", p.long, err)
		}
		return "", nil
	})
	if gone {
		r.step(SuiteAutoPaths, pair.String(), label+" other leg closed by position-manager", func() (string, error) {
			final, err := r.waitStatus(ctx, pos.ID, domain.PositionStatusClosed, r.t.Auto)
			if err != nil {
				return "", err
			}
			if final.CloseReason != domain.CloseReasonAutoClose {
				return "", fmt.Errorf("closed with reason %q, want %q", final.CloseReason, domain.CloseReasonAutoClose)
			}
			return "", nil
		})
	}
	r.afterClose(ctx, SuiteAutoPaths, p, pos, label, 1, settleItem{behindBack: true})
}

// spreadMonitor opens a spread position with a target and a stop-loss close to
// the exit spread and a short max hold, and waits for the monitor to close it.
// A target or a stop-loss cannot be forced: the API refuses one that is already
// met, so the max hold is the backstop and the step says which of the three ended
// the position. A position that only the max hold closed did not test the other
// two, and that is a skip, which fails a run that named the suite.
func (r *runner) spreadMonitor(ctx context.Context, pair Pair) {
	const label = "spread monitor"
	p, err := r.spreadPlan(ctx, pair, spreadMargin, spreadMargin, maxHold)
	if err != nil {
		r.step(SuiteAutoPaths, pair.String(), label+" thresholds", func() (string, error) { return "", err })
		return
	}
	var reason domain.CloseReason
	var pos domain.Position
	closed := r.step(SuiteAutoPaths, pair.String(), label+" closes the position", func() (string, error) {
		created, err := r.openUntilStored(ctx, &p)
		if err != nil {
			return "", err
		}
		pos = created
		final, err := r.waitStatus(ctx, created.ID, domain.PositionStatusClosed, r.t.Open+maxHold+r.t.Auto)
		if err != nil {
			return "", err
		}
		pos, reason = final, final.CloseReason
		switch reason {
		case domain.CloseReasonTargetReached, domain.CloseReasonStopLoss, domain.CloseReasonTimeout:
			return "closed by " + string(reason), nil
		}
		return "", fmt.Errorf("closed with reason %q, want one the spread monitor gives", reason)
	})
	if !closed {
		if pos.ID != "" {
			r.settle = append(r.settle, settleItem{suite: SuiteAutoPaths, pair: pair.String(), label: label, id: pos.ID, plan: p})
		}
		return
	}
	switch reason {
	case domain.CloseReasonTargetReached, domain.CloseReasonStopLoss:
		r.step(SuiteAutoPaths, pair.String(), label+" target or stop-loss path", func() (string, error) {
			return "reached by " + string(reason), nil
		})
	default:
		r.skip(SuiteAutoPaths, pair.String(), label+" target or stop-loss path",
			fmt.Sprintf("neither threshold was met in %s, so only the max hold was tested", maxHold))
	}
	r.afterClose(ctx, SuiteAutoPaths, p, pos, label, 2, settleItem{})
}

// openUntilStored asks for an open and returns the stored position without
// waiting for it to open: a position with thresholds this close may be closed
// before it is seen open. A spread threshold that the API finds already met,
// because the market moved, is recomputed and asked again, a few times.
func (r *runner) openUntilStored(ctx context.Context, p *plan) (domain.Position, error) {
	for attempt := 0; ; attempt++ {
		created, err := r.create(ctx, p.req)
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == "spread_threshold_met" && p.refresh != nil && attempt < 3 {
			if rerr := p.refresh(ctx, &p.req); rerr != nil {
				return created, rerr
			}
			continue
		}
		if err != nil {
			return created, fmt.Errorf("the open was not taken: %w", err)
		}
		return created, nil
	}
}

// ---- negative ----------------------------------------------------------------

// suiteNegative tests what must be refused, each with nothing left at the venues:
// an order over a cap, an open over its max impact, an open while the kill switch
// is on (by gembo, and by position-manager when gembo is not in front of it), any
// order in dry_run, and that a close is let through under the kill switch.
func (r *runner) suiteNegative(ctx context.Context) {
	pair := r.pairs[0]
	r.overImpact(ctx, pair)
	r.overCap(ctx, pair)
	r.killSwitch(ctx, pair)
	r.dryRun(ctx, pair)
}

func (r *runner) overCap(ctx context.Context, pair Pair) {
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)
	p.req.Quantity = p.cand.BaseQty.Mul(decimal.NewFromInt(capMultiple))
	r.refused(ctx, SuiteNegative, p, "an order over the cap", orderguard.RuleOrderNotional, r.create)
}

// overImpact asks for an open with a max impact that no book can meet: the API
// refuses it before anything is stored, and so nothing reaches a venue.
func (r *runner) overImpact(ctx context.Context, pair Pair) {
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)
	p.req.MaxImpact = decimal.RequireFromString(tinyImpact)
	r.notStored(ctx, SuiteNegative, p, "an open over the max impact is refused", "depth_limit")
}

func (r *runner) killSwitch(ctx context.Context, pair Pair) {
	const suite = SuiteNegative
	p := r.newPlan(pair, domain.ArbitrageTypeFunding)

	// A position to close while it is on.
	held, heldOK := r.opened(ctx, suite, &p, "kill switch: a position to close")

	halted := r.step(suite, pair.String(), "kill switch on", func() (string, error) {
		r.halted = true // the cleanup clears it if this step does not get to
		if err := r.env.Gembo.Halt(ctx, "e2e-private"); err != nil {
			return "", fmt.Errorf("could not halt: %w", err)
		}
		return "", r.waitHalted(ctx, true)
	})
	if halted {
		defer func() {
			r.step(suite, pair.String(), "kill switch off again", func() (string, error) {
				if err := r.env.Gembo.Resume(ctx); err != nil {
					// Without this nothing else can open, and the next run would find it on.
					return "", fmt.Errorf("could not clear the kill switch; it is still on: %w", err)
				}
				r.halted = false
				return "", r.waitHalted(ctx, false)
			})
		}()
		r.gemboWillNotOpen(ctx, suite, p)
		// gembo stops that one itself, so position-manager is asked past it.
		r.refused(ctx, suite, p, "an open under the kill switch", orderguard.RuleKillSwitch, r.createPastGembo)
		if heldOK {
			r.step(suite, pair.String(), "a close under the kill switch goes through", func() (string, error) {
				return "", r.closeAsAsked(ctx, held.ID)
			})
			r.afterClose(ctx, suite, p, held, "kill switch: closed", 2, settleItem{})
		}
		return
	}
	if heldOK {
		// The switch was not turned on: close it the ordinary way.
		r.step(suite, pair.String(), "kill switch: close the position", func() (string, error) {
			return "", r.closeAsAsked(ctx, held.ID)
		})
	}
}

// gemboWillNotOpen checks that gembo does not ask for an open while the kill
// switch is on: it fails and says why, and no position is created.
func (r *runner) gemboWillNotOpen(ctx context.Context, suite string, p plan) {
	r.notStored(ctx, suite, p, "gembo will not open under the kill switch", "will not be opened: the platform is halted")
}

// notStored asks gembo for an open that must be refused before it is stored, and
// checks that it was, saying why, with no position created and the accounts
// holding what they held.
func (r *runner) notStored(ctx context.Context, suite string, p plan, name, why string) {
	r.step(suite, p.pair.String(), name, func() (string, error) {
		listed, err := r.env.Gembo.List(ctx)
		if err != nil {
			return "", err
		}
		before, err := r.holdings(ctx, p.long, p.short)
		if err != nil {
			return "", err
		}
		pos, err := r.create(ctx, p.req)
		switch {
		case err == nil:
			return "", fmt.Errorf("it created position %s", pos.ID)
		case !strings.Contains(err.Error(), why):
			return "", fmt.Errorf("the open failed, but not for %q: %w", why, err)
		}
		now, err := r.env.Gembo.List(ctx)
		if err != nil {
			return "", err
		}
		if len(now) != len(listed) {
			return "", fmt.Errorf("%d position(s) before the refused open and %d after", len(listed), len(now))
		}
		return "", r.unchanged(ctx, before, p.long, p.short)
	})
}

func (r *runner) waitHalted(ctx context.Context, want bool) error {
	var last GuardView
	err := r.until(ctx, r.t.Listening, r.t.Poll, func() (bool, error) {
		g, err := r.env.Gembo.Guard(ctx)
		if err != nil {
			return false, err
		}
		last = g
		return g.Halted == want, nil
	})
	if errors.Is(err, errTimeout) {
		return fmt.Errorf("the kill switch did not become %v (halted=%v)", want, last.Halted)
	}
	return err
}

func (r *runner) dryRun(ctx context.Context, pair Pair) {
	const suite = SuiteNegative
	switched := r.step(suite, pair.String(), "position-manager in dry_run", func() (string, error) {
		return "", r.setMode(ctx, orderguard.ModeDryRun)
	})
	if switched {
		p := r.newPlan(pair, domain.ArbitrageTypeFunding)
		r.refused(ctx, suite, p, "an open in dry_run", orderguard.RuleDryRun, r.create)
	}
	// Live again, whatever happened above: a later step and the cleanup need it.
	r.step(suite, pair.String(), "position-manager live again", func() (string, error) {
		return "", r.setMode(ctx, orderguard.ModeLive)
	})
}

// setMode restarts position-manager with the order guard in a mode and waits for
// it to take requests.
func (r *runner) setMode(ctx context.Context, mode orderguard.Mode) error {
	r.pmMode = mode // a restart that fails halfway leaves it unknown: the cleanup puts it live
	if err := r.env.Stack.RestartPositionManager(ctx, mode); err != nil {
		return fmt.Errorf("could not restart position-manager: %w", err)
	}
	_, err := r.waitListening(ctx, mode)
	return err
}

// refused asks, with open, for an open that the order guard must refuse, and
// checks that it did: the position failed, with the rule named, no order was
// sent, and the accounts hold what they held.
func (r *runner) refused(ctx context.Context, suite string, p plan, name string, rule orderguard.Rule,
	open func(context.Context, OpenRequest) (domain.Position, error)) {
	r.step(suite, p.pair.String(), name+" is refused", func() (string, error) {
		before, err := r.holdings(ctx, p.long, p.short)
		if err != nil {
			return "", err
		}
		pos, err := open(ctx, p.req)
		if err != nil {
			return "", fmt.Errorf("the request was turned away before position-manager could: %w", err)
		}
		if _, err := r.waitStatus(ctx, pos.ID, domain.PositionStatusFailed, r.t.Refusal); err != nil {
			return "", fmt.Errorf("the position did not fail: %w", err)
		}
		final, orders, err := r.env.Gembo.Show(ctx, pos.ID)
		if err != nil {
			return "", err
		}
		if !strings.Contains(final.ErrorMessage, string(rule)) {
			return "", fmt.Errorf("it failed, but not by the %s rule: %s", rule, clip(final.ErrorMessage))
		}
		for _, o := range orders {
			if o.ExchangeOrderID != "" {
				return "", fmt.Errorf("an order was sent to %s", o.ExchangeID)
			}
		}
		return "", r.unchanged(ctx, before, p.long, p.short)
	})
}

// unchanged checks that nothing a refusal was about reached a venue. Other
// positions of this run may be open, so the accounts are compared with how they
// were.
func (r *runner) unchanged(ctx context.Context, before map[string]int, venues ...string) error {
	after, err := r.holdings(ctx, venues...)
	if err != nil {
		return err
	}
	for _, v := range venues {
		if after[v] != before[v] {
			return fmt.Errorf("%s held %d position(s) before and %d after the refused open", v, before[v], after[v])
		}
	}
	return nil
}

// holdings counts what each account holds.
func (r *runner) holdings(ctx context.Context, venues ...string) (map[string]int, error) {
	out := map[string]int{}
	for _, v := range venues {
		held, err := r.env.Venues.Open(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("%s: could not list the positions: %w", v, err)
		}
		out[v] = len(held)
	}
	return out, nil
}

// ---- funding -----------------------------------------------------------------

// suiteFunding holds a funding position through a settlement and checks that the
// funding paid is recorded and agrees with the venues' ledgers. It needs a
// market whose two venues settle soon and together. A run that did not name the
// suite skips it when there is none; one that did waits longer for one and fails
// when there is none.
func (r *runner) suiteFunding(ctx context.Context) {
	const suite = SuiteFunding
	ahead := r.t.FundingMax
	if r.spec.SuitesNamed {
		ahead = r.t.FundingWait
	}
	snap, err := r.env.Market.Snapshot(ctx, r.spec.Venues)
	if err != nil {
		// A command that fails is a failure, not a market that is missing.
		r.step(suite, "", "market", func() (string, error) { return "", fmt.Errorf("the quotes could not be read: %w", err) })
		return
	}
	r.snap = snap
	want := Window{Funding: true, Min: r.t.FundingLead, Max: ahead, Together: 2 * time.Minute}

	var best Candidate
	var bestPair Pair
	found := false
	for _, pair := range r.spec.AllPairs() {
		c, _, ok := r.cheapest(ctx, pair, snap, want)
		if ok && (!found || c.EstCost.LessThan(best.EstCost)) {
			best, bestPair, found = c, pair, true
		}
	}
	if !found {
		r.skip(suite, "", "market", fmt.Sprintf("no market passes the rules with both venues settling within %s of each other, between %s and %s from now",
			want.Together, want.Min, want.Max))
		return
	}
	r.chosen[bestPair] = best
	r.rep.Selected[bestPair.String()+" (funding)"] = best.Symbol
	settleAt := best.A.Funding.NextFundingTime
	if t := best.B.Funding.NextFundingTime; t.After(settleAt) {
		settleAt = t
	}

	p := r.newPlan(bestPair, domain.ArbitrageTypeFunding)
	p.req.MaxImpact = decimal.RequireFromString(generousImpact)
	pos, ok := r.opened(ctx, suite, &p, "funding")
	if !ok {
		return
	}
	r.step(suite, bestPair.String(), "funding recorded for both legs", func() (string, error) {
		timeout := settleAt.Sub(r.clk.Now()) + r.t.Ledger
		var legs map[string]int
		err := r.until(ctx, timeout, ledgerPoll, func() (bool, error) {
			cur, _, err := r.env.Gembo.Show(ctx, pos.ID)
			if err != nil {
				return false, err
			}
			if cur.Status != domain.PositionStatusOpen {
				return false, fmt.Errorf("the position is %s while it was to be held through the settlement: %s", cur.Status, clip(cur.ErrorMessage))
			}
			payments, err := r.env.Gembo.Funding(ctx, pos.ID)
			if err != nil {
				return false, err
			}
			legs = map[string]int{}
			for _, f := range payments {
				legs[f.Leg]++
			}
			return legs["long"] > 0 && legs["short"] > 0, nil
		})
		if errors.Is(err, errTimeout) {
			return "", fmt.Errorf("after the settlement at %s, %d long and %d short payment(s) were recorded", settleAt.UTC().Format("15:04:05"), legs["long"], legs["short"])
		}
		return "", err
	})
	r.step(suite, bestPair.String(), "funding close", func() (string, error) {
		return "", r.closeAsAsked(ctx, pos.ID)
	})
	r.afterClose(ctx, suite, p, pos, "funding", 2, settleItem{funding: true})
}

// ---- end of run: P&L, ledgers and equity ---------------------------------------

// stepEquity waits, for all of the run's positions at once, until each has a
// complete P&L and a ledger verdict, checks them, and then compares each traded
// account's equity change with the P&L of its positions.
func (r *runner) stepEquity(ctx context.Context) {
	if len(r.settle) == 0 {
		return
	}
	r.stepSettled(ctx)
	r.stepAccounts(ctx)
}

type settleState struct {
	item    settleItem
	pnlDone bool
	recDone bool
	pnlWhy  string // what the last read said, when it is not done
	recWhy  string
}

func (r *runner) stepSettled(ctx context.Context) {
	states := make([]*settleState, len(r.settle))
	for i, it := range r.settle {
		states[i] = &settleState{item: it}
	}
	_ = r.until(ctx, r.t.Ledger, ledgerPoll, func() (bool, error) {
		all := true
		for _, s := range states {
			if !s.pnlDone {
				r.readPnL(ctx, s)
			}
			if !s.recDone {
				r.readReconciliation(ctx, s)
			}
			all = all && s.pnlDone && s.recDone
		}
		return all, nil
	})
	for _, s := range states {
		it := s.item
		if !s.pnlDone {
			r.step(it.suite, it.pair, it.label+" P&L", func() (string, error) {
				return "", fmt.Errorf("not complete after %s: %s", r.t.Ledger, s.pnlWhy)
			})
		}
		if !s.recDone {
			r.step(it.suite, it.pair, it.label+" ledger reconciliation", func() (string, error) {
				return "", fmt.Errorf("no verdict after %s: %s", r.t.Ledger, s.recWhy)
			})
		}
	}
}

// readPnL reads a position's P&L once and records the step when it is complete,
// or when gembo fails to read it.
func (r *runner) readPnL(ctx context.Context, s *settleState) {
	it := s.item
	pnl, err := r.env.Gembo.PnL(ctx, it.id)
	switch {
	case ctx.Err() != nil:
		s.pnlWhy = ctx.Err().Error()
	case err != nil:
		s.pnlDone = true
		r.step(it.suite, it.pair, it.label+" P&L", func() (string, error) { return "", err })
	case !pnl.Complete:
		s.pnlWhy = "incomplete: " + clip(strings.Join(pnl.Issues, "; "))
	default:
		s.pnlDone = true
		r.step(it.suite, it.pair, it.label+" P&L", func() (string, error) {
			return predictionNote(pnl), r.checkPnL(ctx, it, pnl)
		})
	}
}

// checkPnL checks that a position's net P&L is made of what it should be.
func (r *runner) checkPnL(ctx context.Context, it settleItem, pnl domain.PositionPnL) error {
	var problems []string
	qty := it.plan.baseQty()
	for _, leg := range []struct {
		l     domain.LegPnL
		venue string
	}{{pnl.Long, it.plan.long}, {pnl.Short, it.plan.short}} {
		l := leg.l
		if l.ExchangeID != leg.venue {
			problems = append(problems, fmt.Sprintf("the %s leg is on %s, want %s", l.Leg, l.ExchangeID, leg.venue))
		}
		if !near(l.OpenedBaseQty, qty) || !near(l.ClosedBaseQty, qty) {
			problems = append(problems, fmt.Sprintf("%s leg opened %s and closed %s, want %s of both", l.Leg, l.OpenedBaseQty, l.ClosedBaseQty, qty))
		}
		if !l.Fees.IsPositive() {
			problems = append(problems, fmt.Sprintf("%s leg has no fees: a market order on a venue pays one", l.Leg))
		}
		notional := it.plan.cand.Notional[leg.venue].Mul(it.plan.times())
		if limit := notional.Mul(decimal.RequireFromString(feeSanityPct)).Div(decimal.NewFromInt(100)); l.Fees.GreaterThan(limit) {
			problems = append(problems, fmt.Sprintf("%s leg fees %s are over %s%% of the order's value", l.Leg, l.Fees, feeSanityPct))
		}
		if !near(l.Net, l.PricePnL.Add(l.Funding).Sub(l.Fees)) {
			problems = append(problems, fmt.Sprintf("%s leg net %s is not price %s + funding %s - fees %s", l.Leg, l.Net, l.PricePnL, l.Funding, l.Fees))
		}
	}
	// With a max impact both books were read before the orders, and what they
	// predicted is set beside the fills. Without one no book was.
	switch p := pnl.Predicted; {
	case it.plan.req.MaxImpact.IsZero():
		if p != nil {
			problems = append(problems, "a predicted fill for a position opened with no max impact")
		}
	case p == nil || p.Long == nil || p.Short == nil:
		problems = append(problems, "no predicted fill on both legs, although the position was opened with a max impact")
	}
	if !near(pnl.Net, pnl.Long.Net.Add(pnl.Short.Net)) {
		problems = append(problems, fmt.Sprintf("net %s is not the legs' %s + %s", pnl.Net, pnl.Long.Net, pnl.Short.Net))
	}
	if it.funding {
		payments, err := r.env.Gembo.Funding(ctx, it.id)
		switch {
		case err != nil:
			problems = append(problems, "could not read the funding payments: "+err.Error())
		default:
			sum := decimal.Zero
			for _, f := range payments {
				sum = sum.Add(f.Payment)
			}
			if pnl.Funding.IsZero() {
				problems = append(problems, "the P&L has no funding although a settlement was held through")
			} else if !near(pnl.Funding, sum) {
				problems = append(problems, fmt.Sprintf("funding in the P&L is %s, the payments add up to %s", pnl.Funding, sum))
			}
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// predictionNote is what the books predicted and what filled, for the report of a
// run. Prices are public market data.
func predictionNote(pnl domain.PositionPnL) string {
	if pnl.Predicted == nil {
		return ""
	}
	var parts []string
	for _, leg := range []struct {
		name string
		p    *domain.LegPrediction
	}{{"long", pnl.Predicted.Long}, {"short", pnl.Predicted.Short}} {
		if leg.p != nil {
			parts = append(parts, fmt.Sprintf("%s quoted %s predicted %s filled %s", leg.name,
				leg.p.QuotedPrice, leg.p.PredictedPrice.Round(8), leg.p.FilledPrice.Round(8)))
		}
	}
	return strings.Join(parts, "; ")
}

// readReconciliation reads a position's ledger verdict once and records the step
// when there is one, or when gembo fails to read it.
func (r *runner) readReconciliation(ctx context.Context, s *settleState) {
	it := s.item
	rec, err := r.env.Gembo.Reconciliation(ctx, it.id)
	switch {
	case ctx.Err() != nil:
		s.recWhy = ctx.Err().Error()
	case err != nil:
		s.recDone = true
		r.step(it.suite, it.pair, it.label+" ledger reconciliation", func() (string, error) { return "", err })
	case rec.Status == domain.ReconcileIncomplete:
		s.recWhy = "incomplete: " + clip(strings.Join(rec.Issues, "; "))
	default:
		s.recDone = true
		r.step(it.suite, it.pair, it.label+" ledger reconciliation", func() (string, error) {
			if rec.Status == domain.ReconcileMatches {
				return "", nil
			}
			var parts []string
			for _, leg := range rec.Legs {
				for _, p := range leg.Parts {
					if !p.Within {
						parts = append(parts, fmt.Sprintf("%s %s: Gembo %s, ledger %s", leg.ExchangeID, p.Part, p.Gembo, p.Ledger))
					}
				}
			}
			return "", fmt.Errorf("%s: %s", rec.Status, strings.Join(parts, "; "))
		})
	}
}

// stepAccounts compares, for each account that traded, the change of its equity
// with the net P&L of the positions on it, as the API's reconciliation does.
//
// The change is taken between two records of the balance with nothing open,
// around a position, and position-manager makes such a record when a position
// closes. An account with one position of the run therefore has none from before
// it: its comparison is skipped, also in a suite named by flag, and is never a
// pass. A verdict of "differs" fails it all the same.
func (r *runner) stepAccounts(ctx context.Context) {
	traded := map[string]int{} // the run's positions on each account
	for _, it := range r.settle {
		traded[it.plan.long]++
		traded[it.plan.short]++
	}
	mine := map[string]bool{}
	for _, id := range r.created {
		mine[id] = true
	}
	var last domain.LedgerReconciliation
	judged := func(rec domain.LedgerReconciliation) map[string]domain.AccountReconciliation {
		out := map[string]domain.AccountReconciliation{}
		for _, a := range rec.Accounts {
			if traded[a.ExchangeID] > 0 && a.Judged {
				out[a.ExchangeID] = a
			}
		}
		return out
	}
	err := r.until(ctx, r.t.Ledger, ledgerPoll, func() (bool, error) {
		rec, err := r.env.Gembo.Equity(ctx)
		if err != nil {
			return false, err
		}
		last = rec
		got := judged(rec)
		for venue, positions := range traded {
			if _, ok := got[venue]; !ok && positions > 1 {
				return false, nil
			}
		}
		return true, nil
	})
	got := judged(last)
	const name = "account equity against P&L"
	for _, venue := range r.spec.Venues {
		if traded[venue] == 0 {
			continue
		}
		a, ok := got[venue]
		if traded[venue] == 1 && a.Status != domain.ReconcileDiffers {
			r.record(Step{Suite: "equity", Pair: venue, Name: name, Status: StatusSkip,
				Detail: "one position on this account: no record of its balance from before it to compare with"})
			continue
		}
		r.step("equity", venue, name, func() (string, error) {
			if !ok {
				why := "no verdict"
				for _, acc := range last.Accounts {
					if acc.ExchangeID == venue && len(acc.Issues) > 0 {
						why = clip(strings.Join(acc.Issues, "; "))
					}
				}
				return "", fmt.Errorf("%s (after %s; err=%v)", why, r.t.Ledger, err)
			}
			if a.Status != domain.ReconcileMatches {
				return "", fmt.Errorf("%s: equity change %s, positions' net %s, unowned %s, unexplained %s (tolerance %s)",
					a.Status, a.EquityChange, a.PositionNet, a.Unowned, a.Unexplained, a.Tolerance)
			}
			return "", nil
		})
	}
	r.step("equity", "", "no position of this run differs from its ledger", func() (string, error) {
		if err != nil && !errors.Is(err, errTimeout) {
			return "", fmt.Errorf("the ledgers could not be compared: %w", err)
		}
		var bad []string
		for _, p := range last.Positions {
			if mine[p.PositionID] {
				bad = append(bad, fmt.Sprintf("%s %s", p.PositionID, p.Status))
			}
		}
		if len(bad) > 0 {
			return "", errors.New(strings.Join(bad, "; "))
		}
		return "", nil
	})
}

// near reports whether two amounts agree to the precision a venue states them in:
// within a millionth of the larger, or 1e-9.
func near(a, b decimal.Decimal) bool {
	diff := a.Sub(b).Abs()
	tol := decimal.Max(a.Abs(), b.Abs()).Mul(decimal.RequireFromString("0.000001"))
	return diff.LessThanOrEqual(decimal.Max(tol, decimal.RequireFromString("0.000000001")))
}
