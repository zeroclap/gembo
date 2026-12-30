package e2eprivate

// The rules suite (issue #362): a deal entered and exited by funding and spread
// rules, the other path that opens and closes with nobody asking.
//
// A market cannot be made to move, so a rule is made to hold by a limit every
// market is within, or never to hold by one none is, and a rule that holds later
// is one that is changed. An order is stopped half way by the leg cap: three
// chunks are asked for and only two fit under it, so it waits there for as long
// as the scenario needs. Each scenario checks, from the execution log alone,
// that every order it sent, what each filled and how it ended can be rebuilt.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
)

const (
	alwaysFunding = "funding_apr > -100000"
	neverFunding  = "funding_apr > 100000"
	alwaysSpread  = "spread > -100"
	// The exit's: a spread is never below -100 %, and always below 100 %.
	neverExit         = "spread < -100"
	alwaysExit        = "spread < 100"
	alwaysExitFunding = "funding_apr < 100000"
	neverExitFunding  = "funding_apr < -100000"

	// ruleConfirm is how long a rule of the run has to hold.
	ruleConfirm = 2 * time.Second
	// ruleExpiry is how long the entry that is left to expire has: long enough
	// for its two chunks, short enough to wait for.
	ruleExpiry = 90 * time.Second
	// ruleMaxHold is the max hold that is waited for, and ruleLongHold one that
	// is never reached.
	ruleMaxHold  = 45 * time.Second
	ruleLongHold = time.Hour
	// ruleStop is a stop-loss that any exit spread above zero has reached.
	ruleStop = "0.000001"
	// halfwayChunks is what an order that is stopped half way asks for, and
	// halfwayIn what gets in under the leg cap.
	halfwayChunks = 3
	halfwayIn     = 2
	// capHold begins the reason of an order the order guard holds.
	capHold = "order_guard"
	// logWait is how long the last record of an order is given to be written.
	logWait = 15 * time.Second
)

// ruleRun is one scenario: the pair it trades and the deal it armed.
type ruleRun struct {
	r    *runner
	name string
	// p is the plan of one chunk; of(n) is the plan of n of them.
	p    plan
	deal string
}

// of is the plan of n chunks, which the checks of what is held are made with.
func (s *ruleRun) of(n int) plan {
	p := s.p
	p.units = n
	p.req.Quantity = p.cand.BaseQty.Mul(decimal.NewFromInt(int64(n)))
	return p
}

func (s *ruleRun) step(name string, fn func() error) bool {
	return s.r.step(SuiteRules, s.p.pair.String(), s.name+": "+name, func() (string, error) { return "", fn() })
}

// suiteRules runs the scenarios of entry and exit by rules on the cheapest pair.
// Each leaves both accounts flat; one that does not is closed, and nothing more
// is armed when it cannot be.
func (r *runner) suiteRules(ctx context.Context) {
	pair := r.pairs[0]
	for _, scenario := range []struct {
		name    string
		halfway bool
		run     func(context.Context, *ruleRun)
	}{
		{"met later, exit by the first rule", false, r.rulesMetLater},
		{"spread alone, exit by the second rule", false, r.rulesSecondRule},
		{"half way, restart and cancel", true, r.rulesHalfway},
		{"half way, operator close", true, r.rulesOperatorClose},
		{"half way, expiry", true, r.rulesExpiry},
		{"stop-loss", false, r.rulesStopLoss},
		{"max hold", false, r.rulesMaxHold},
	} {
		if ctx.Err() != nil {
			return
		}
		s := &ruleRun{r: r, name: scenario.name, p: r.newPlan(pair, domain.ArbitrageTypeFunding)}
		s.p.req.MaxImpact = decimal.RequireFromString(generousImpact)
		if why := r.halfwayUnfit(s.p); scenario.halfway && why != "" {
			r.skip(SuiteRules, pair.String(), scenario.name, why)
			continue
		}
		scenario.run(ctx, s)
		if !r.endRules(ctx, s) {
			return
		}
	}
}

// halfwayUnfit says why an order of this market cannot be stopped half way by
// the leg cap, or "": two of its chunks must fit under it and three must not.
func (r *runner) halfwayUnfit(p plan) string {
	value := decimal.Zero
	for _, v := range p.cand.Notional {
		value = decimal.Max(value, v)
	}
	// A little over two chunks, for a price that moves on the way.
	two := value.Mul(decimal.RequireFromString("2.04"))
	switch {
	case !r.maxLeg.IsPositive():
		return "the leg cap is not known"
	case two.GreaterThan(r.maxLeg):
		return fmt.Sprintf("two orders of this market are over the leg cap of %s", r.maxLeg)
	case !value.Mul(decimal.NewFromInt(halfwayChunks)).GreaterThan(r.maxLeg):
		return fmt.Sprintf("three orders of this market fit under the leg cap of %s", r.maxLeg)
	}
	return ""
}

// endRules makes sure a scenario left nothing: no order that still waits and
// nothing held. It reports whether the next one may run.
func (r *runner) endRules(ctx context.Context, s *ruleRun) bool {
	if ctx.Err() != nil {
		return false
	}
	// An order that has ended refuses the cancel, which is as good.
	for _, id := range r.ruleOrders {
		_ = r.env.API.CancelRules(ctx, id)
	}
	if r.expectFlat(ctx, s.p.long, s.p.short) == nil {
		return true
	}
	return r.step(SuiteRules, s.p.pair.String(), s.name+": close what was left", func() (string, error) {
		active, err := r.env.API.Active(ctx)
		if err != nil {
			return "", err
		}
		for _, p := range active {
			if err := r.closeAsAsked(ctx, p.ID); err != nil {
				return "", err
			}
		}
		return "", r.expectFlat(ctx, s.p.long, s.p.short)
	})
}

// armRules arms a deal of the whole size of p with these rules and notes it for
// the cleanup.
func (s *ruleRun) armRules(ctx context.Context, p plan, req RulesRequest) (domain.WorkOrder, error) {
	req.Symbol, req.Long, req.Short = p.req.Symbol, p.long, p.short
	req.Quantity, req.Leverage, req.MaxImpact = p.req.Quantity, p.req.Leverage, p.req.MaxImpact
	if req.ExpiresIn == 0 {
		req.ExpiresIn = armedFor
	}
	req.ConfirmFor = ruleConfirm
	d, w, err := s.r.env.Gembo.ArmRules(ctx, req)
	if d.ID != "" {
		// Orders may be sent from here on with nobody asking.
		s.r.mayHold = true
		s.r.armed = append(s.r.armed, d.ID)
		s.deal = d.ID
	}
	if w.ID != "" {
		s.r.ruleOrders = append(s.r.ruleOrders, w.ID)
	}
	return w, err
}

// waitOrder waits for a work order to be what done says. One that ended without
// being it fails at once, and time running out fails with what the order says.
func (r *runner) waitOrder(ctx context.Context, id string, timeout time.Duration,
	done func(domain.WorkOrder) bool) (domain.WorkOrder, error) {
	var last domain.WorkOrder
	err := r.until(ctx, timeout, r.t.Poll, func() (bool, error) {
		w, err := r.env.Gembo.Rules(ctx, id)
		if err != nil {
			return false, err
		}
		last = w
		if w.PositionID != "" && !slices.Contains(r.created, w.PositionID) {
			r.created = append(r.created, w.PositionID)
		}
		if done(w) {
			return true, nil
		}
		if w.State == domain.WorkEnded {
			return false, fmt.Errorf("the order ended (%s) with %d chunk(s)", w.EndReason, w.Chunks)
		}
		return false, nil
	})
	if errors.Is(err, errTimeout) {
		err = fmt.Errorf("after %s the order is %s in the %s phase with %d chunk(s), held by %q %s", timeout,
			last.State, last.Phase, last.Chunks, last.HoldReason, clip(last.HoldDetail))
	}
	return last, err
}

// ended waits for an order to end and checks why it did.
func (r *runner) ended(ctx context.Context, id string, timeout time.Duration, reason string) (domain.WorkOrder, error) {
	w, err := r.waitOrder(ctx, id, timeout, func(w domain.WorkOrder) bool { return w.State == domain.WorkEnded })
	if err == nil && w.EndReason != reason {
		err = fmt.Errorf("the order ended %q, want %q", w.EndReason, reason)
	}
	return w, err
}

// entered checks that an order that was entered holds n chunks: the position is
// open, each venue holds its legs, its orders are recorded, and the order's
// progress adds up to them.
func (s *ruleRun) entered(ctx context.Context, w domain.WorkOrder, n int) (domain.Position, error) {
	r, p := s.r, s.of(n)
	if w.PositionID == "" {
		return domain.Position{}, errors.New("the order has no position")
	}
	pos, err := r.waitStatus(ctx, w.PositionID, domain.PositionStatusOpen, r.t.Open)
	if err != nil {
		return pos, err
	}
	if w.Progress.EntryChunks != n || !near(w.Progress.EntryBaseQty, p.req.Quantity) {
		return pos, fmt.Errorf("the order says %d chunk(s) filled %s, want %d and %s", w.Progress.EntryChunks,
			w.Progress.EntryBaseQty, n, p.req.Quantity)
	}
	if err := r.checkLegs(ctx, p, pos); err != nil {
		return pos, err
	}
	return pos, r.checkOrders(ctx, p, pos.ID, 0, "")
}

// closedBy waits for a position to be closed and checks why.
func (s *ruleRun) closedBy(ctx context.Context, id string, reason domain.CloseReason) (domain.Position, error) {
	pos, err := s.r.waitStatus(ctx, id, domain.PositionStatusClosed, s.r.t.Close)
	if err == nil && pos.CloseReason != reason {
		err = fmt.Errorf("closed with reason %q, want %q", pos.CloseReason, reason)
	}
	return pos, err
}

// closed checks a position of n chunks that was closed in closes orders, and
// queues its P&L and ledger verdict.
func (s *ruleRun) closed(ctx context.Context, pos domain.Position, n, closes int) {
	s.r.afterClose(ctx, SuiteRules, s.of(n), pos, s.name+":", closes, settleItem{})
}

// dealSays is what a deal's trace must say its rules did.
type dealSays struct {
	end                     string
	entryChunks, exitChunks int
	exitRule                int
	trigger                 string
}

// recorded checks that the closed deal tells what its rules did (deals show).
func (s *ruleRun) recorded(ctx context.Context, pos domain.Position, want dealSays) {
	s.step("deal recorded", func() error {
		if pos.DealID != s.deal {
			return fmt.Errorf("the position names deal %q, want %q", pos.DealID, s.deal)
		}
		got, err := s.r.env.Gembo.Deal(ctx, s.deal)
		if err != nil {
			return err
		}
		rules := got.Rules
		switch {
		case got.Deal.State != domain.DealStateClosed:
			return fmt.Errorf("the deal is %s, want closed", got.Deal.State)
		case rules == nil:
			return errors.New("the deal says nothing of its rules")
		case rules.EndReason != want.end:
			return fmt.Errorf("the deal says the order ended %q, want %q", rules.EndReason, want.end)
		case rules.Entry == nil || rules.Entry.Chunks != want.entryChunks || !rules.Entry.SpreadPct.Valid:
			return fmt.Errorf("the deal does not tell its %d entry chunk(s) and their spread", want.entryChunks)
		case want.exitChunks > 0 && (rules.Exit == nil || rules.Exit.Chunks != want.exitChunks):
			return fmt.Errorf("the deal does not tell its %d exit chunk(s)", want.exitChunks)
		case want.exitRule > 0 && rules.Exit.Rule != want.exitRule:
			return fmt.Errorf("the deal says exit rule %d fired, want %d", rules.Exit.Rule, want.exitRule)
		case want.trigger != "" && (rules.Exit == nil || rules.Exit.Trigger != want.trigger):
			return fmt.Errorf("the deal does not say the exit was ended by %q", want.trigger)
		}
		return nil
	})
}

// ---- scenarios ------------------------------------------------------------------

// rulesMetLater arms a funding rule that does not hold, which opens nothing,
// changes it to one that does, and gives the open position two exit rules of
// which the first holds.
func (r *runner) rulesMetLater(ctx context.Context, s *ruleRun) {
	p := s.of(1)
	var w domain.WorkOrder
	ok := s.step("waits while the rule does not hold", func() error {
		before, err := r.holdings(ctx, p.long, p.short)
		if err != nil {
			return err
		}
		if w, err = s.armRules(ctx, p, RulesRequest{Enter: []string{neverFunding}}); err != nil {
			return fmt.Errorf("the deal was not armed: %w", err)
		}
		if err := r.clk.Sleep(ctx, armedQuiet); err != nil {
			return err
		}
		got, err := r.env.Gembo.Rules(ctx, w.ID)
		if err != nil {
			return err
		}
		if got.State != domain.WorkWaiting || got.Phase != domain.WorkEntry || got.Chunks != 0 || got.PositionID != "" {
			return fmt.Errorf("the order is %s in the %s phase with %d chunk(s), want it waiting with none",
				got.State, got.Phase, got.Chunks)
		}
		return r.unchanged(ctx, before, p.long, p.short)
	})
	var pos domain.Position
	ok = ok && s.step("enters once the changed rule holds", func() error {
		if _, err := r.env.Gembo.ChangeRules(ctx, w.ID, RulesRequest{Enter: []string{alwaysFunding}}); err != nil {
			return fmt.Errorf("the rules were not changed: %w", err)
		}
		var err error
		if w, err = r.ended(ctx, w.ID, r.t.Auto, domain.WorkComplete); err != nil {
			return err
		}
		pos, err = s.entered(ctx, w, 1)
		return err
	})
	if !ok {
		return
	}
	s.step("entry rebuilt from the log", func() error { return r.checkExecutionLog(ctx, w.ID, pos.ID, "open") })
	s.exitByRule(ctx, pos, 1, RulesRequest{Exit: []string{alwaysExit, neverExitFunding}})
}

// rulesSecondRule enters on a spread rule alone and gives the position two exit
// rules, which close all at once, of which the second holds.
func (r *runner) rulesSecondRule(ctx context.Context, s *ruleRun) {
	p := s.of(1)
	var (
		w   domain.WorkOrder
		pos domain.Position
	)
	if !s.step("enters at once", func() error {
		var err error
		if w, err = s.armRules(ctx, p, RulesRequest{Enter: []string{alwaysSpread}}); err != nil {
			return fmt.Errorf("the deal was not armed: %w", err)
		}
		if w, err = r.ended(ctx, w.ID, r.t.Auto, domain.WorkComplete); err != nil {
			return err
		}
		pos, err = s.entered(ctx, w, 1)
		return err
	}) {
		return
	}
	s.step("entry rebuilt from the log", func() error { return r.checkExecutionLog(ctx, w.ID, pos.ID, "open") })
	s.exitByRule(ctx, pos, 2, RulesRequest{ExitAll: []string{neverExit, alwaysExitFunding}})
}

// exitByRule gives an open position of one chunk exit rules, of which rule
// holds, and checks the exit.
func (s *ruleRun) exitByRule(ctx context.Context, pos domain.Position, rule int, req RulesRequest) {
	r := s.r
	var x domain.WorkOrder
	if !s.step("exits by the rule that holds", func() error {
		req.MaxHold, req.AtMaxHold, req.ConfirmFor = ruleLongHold, domain.AtMaxHoldClose, ruleConfirm
		var err error
		if x, err = r.env.Gembo.AddRules(ctx, pos.ID, req); err != nil {
			return fmt.Errorf("the exit rules were not taken: %w", err)
		}
		r.ruleOrders = append(r.ruleOrders, x.ID)
		if x, err = r.ended(ctx, x.ID, r.t.Auto, string(domain.CloseReasonExitRule)); err != nil {
			return err
		}
		if x.Progress.ExitRule != rule {
			return fmt.Errorf("exit rule %d fired, want %d", x.Progress.ExitRule, rule)
		}
		pos, err = s.closedBy(ctx, pos.ID, domain.CloseReasonExitRule)
		return err
	}) {
		return
	}
	s.step("exit rebuilt from the log", func() error { return r.checkExecutionLog(ctx, x.ID, pos.ID, "close") })
	s.closed(ctx, pos, 1, 2)
	s.recorded(ctx, pos, dealSays{end: string(domain.CloseReasonExitRule), entryChunks: 1, exitChunks: 1, exitRule: rule})
}

// halfway arms three chunks, of which the leg cap lets two in, and waits there.
func (s *ruleRun) halfway(ctx context.Context, req RulesRequest) (domain.WorkOrder, domain.Position, bool) {
	r := s.r
	var (
		w   domain.WorkOrder
		pos domain.Position
	)
	ok := s.step("two chunks enter and the cap holds the third", func() error {
		req.Chunk = s.p.cand.BaseQty
		var err error
		if w, err = s.armRules(ctx, s.of(halfwayChunks), req); err != nil {
			return fmt.Errorf("the deal was not armed: %w", err)
		}
		if w, err = r.waitOrder(ctx, w.ID, r.t.Auto, func(w domain.WorkOrder) bool {
			return w.State == domain.WorkWaiting && w.Progress.EntryChunks == halfwayIn &&
				strings.HasPrefix(w.HoldReason, capHold)
		}); err != nil {
			return err
		}
		pos, err = s.entered(ctx, w, halfwayIn)
		return err
	})
	return w, pos, ok
}

// unmoved checks that an order stopped half way has sent nothing more.
func (s *ruleRun) unmoved(ctx context.Context, id string, pos domain.Position) error {
	r, p := s.r, s.of(halfwayIn)
	if err := r.clk.Sleep(ctx, armedQuiet); err != nil {
		return err
	}
	w, err := r.env.Gembo.Rules(ctx, id)
	if err != nil {
		return err
	}
	if w.State != domain.WorkWaiting || w.Chunks != halfwayIn {
		return fmt.Errorf("the order is %s with %d chunk(s), want it waiting with %d", w.State, w.Chunks, halfwayIn)
	}
	if err := r.checkOrders(ctx, p, pos.ID, 0, ""); err != nil {
		return err
	}
	return r.checkLegs(ctx, p, pos)
}

// rulesHalfway stops an order half way, restarts position-manager under it,
// cancels its entry and lets its exit rules close what entered, by chunks.
func (r *runner) rulesHalfway(ctx context.Context, s *ruleRun) {
	w, pos, ok := s.halfway(ctx, RulesRequest{
		OpenRequest: OpenRequest{MaxHold: ruleLongHold}, AtMaxHold: domain.AtMaxHoldClose,
		Enter: []string{alwaysFunding + " and " + alwaysSpread}, Exit: []string{neverExit},
	})
	if !ok {
		return
	}
	ok = s.step("a restart sends nothing again", func() error {
		if err := r.env.Stack.RestartPositionManager(ctx, r.pmMode); err != nil {
			return fmt.Errorf("could not restart position-manager: %w", err)
		}
		if _, err := r.waitListening(ctx, r.pmMode); err != nil {
			return err
		}
		return s.unmoved(ctx, w.ID, pos)
	})
	ok = ok && s.step("cancelling the entry keeps what entered", func() error {
		got, err := r.env.Gembo.CancelRules(ctx, w.ID, "entry")
		if err != nil {
			return fmt.Errorf("could not cancel: %w", err)
		}
		if got.Phase != domain.WorkExit || got.State == domain.WorkEnded || got.EntryEndReason != domain.WorkCancelled {
			return fmt.Errorf("the order is %s in the %s phase, its entry ended %q", got.State, got.Phase, got.EntryEndReason)
		}
		return r.checkLegs(ctx, s.of(halfwayIn), pos)
	})
	ok = ok && s.step("exits by chunks once the changed rule holds", func() error {
		req := RulesRequest{Exit: []string{alwaysExit}, ExitChunk: s.p.cand.BaseQty}
		if _, err := r.env.Gembo.ChangeRules(ctx, w.ID, req); err != nil {
			return fmt.Errorf("the rules were not changed: %w", err)
		}
		var err error
		if w, err = r.ended(ctx, w.ID, r.t.Auto, string(domain.CloseReasonExitRule)); err != nil {
			return err
		}
		if w.Progress.ExitChunks != halfwayIn {
			return fmt.Errorf("the exit took %d chunk(s), want %d", w.Progress.ExitChunks, halfwayIn)
		}
		pos, err = s.closedBy(ctx, pos.ID, domain.CloseReasonExitRule)
		return err
	})
	if !ok {
		return
	}
	s.step("rebuilt from the log", func() error { return r.checkExecutionLog(ctx, w.ID, pos.ID, "open", "close") })
	s.closed(ctx, pos, halfwayIn, 2*halfwayIn)
	s.recorded(ctx, pos, dealSays{end: string(domain.CloseReasonExitRule),
		entryChunks: halfwayIn, exitChunks: halfwayIn, exitRule: 1})
}

// rulesOperatorClose closes by hand what an order has entered half way, which
// ends the order. A close that meets a chunk on its way to a venue cannot be
// brought about against real venues; position-manager's tests have it.
func (r *runner) rulesOperatorClose(ctx context.Context, s *ruleRun) {
	w, pos, ok := s.halfway(ctx, RulesRequest{
		OpenRequest: OpenRequest{MaxHold: ruleLongHold}, AtMaxHold: domain.AtMaxHoldClose,
		Enter: []string{alwaysFunding}, Exit: []string{neverExit},
	})
	if !ok {
		return
	}
	if !s.step("an operator close ends the order", func() error {
		if err := r.closeAsAsked(ctx, pos.ID); err != nil {
			return err
		}
		if err := r.clk.Sleep(ctx, armedQuiet); err != nil {
			return err
		}
		got, err := r.ended(ctx, w.ID, r.t.Close, string(domain.CloseReasonNormal))
		if err != nil {
			return err
		}
		if got.Chunks != halfwayIn {
			return fmt.Errorf("the order has %d chunk(s), want %d and none after the close", got.Chunks, halfwayIn)
		}
		pos, err = s.closedBy(ctx, pos.ID, domain.CloseReasonNormal)
		return err
	}) {
		return
	}
	s.step("rebuilt from the log", func() error { return r.checkExecutionLog(ctx, w.ID, pos.ID, "open") })
	s.closed(ctx, pos, halfwayIn, 2)
	s.recorded(ctx, pos, dealSays{end: string(domain.CloseReasonNormal), entryChunks: halfwayIn})
}

// rulesExpiry lets the entry of an order stopped half way expire: what entered
// is kept, and with no exit rules it is the operator's to close.
func (r *runner) rulesExpiry(ctx context.Context, s *ruleRun) {
	w, pos, ok := s.halfway(ctx, RulesRequest{Enter: []string{alwaysFunding}, ExpiresIn: ruleExpiry})
	if !ok {
		return
	}
	if !s.step("expires with what entered", func() error {
		var err error
		if w, err = r.ended(ctx, w.ID, ruleExpiry+r.t.Auto, domain.WorkExpired); err != nil {
			return err
		}
		if err := r.checkOrders(ctx, s.of(halfwayIn), pos.ID, 0, ""); err != nil {
			return err
		}
		return r.checkLegs(ctx, s.of(halfwayIn), pos)
	}) {
		return
	}
	s.step("rebuilt from the log", func() error { return r.checkExecutionLog(ctx, w.ID, pos.ID, "open") })
	if !s.step("close", func() error { return r.closeAsAsked(ctx, pos.ID) }) {
		return
	}
	s.closed(ctx, pos, halfwayIn, 2)
	s.recorded(ctx, pos, dealSays{end: domain.WorkExpired, entryChunks: halfwayIn})
}

// exitAbove turns p so that the spread it can be closed at is above zero now,
// which is what a stop-loss of almost nothing has reached.
func (s *ruleRun) exitAbove(ctx context.Context) error {
	p := &s.p
	snap, err := s.r.env.Market.Snapshot(ctx, []string{p.long, p.short})
	if err != nil {
		return fmt.Errorf("could not read the quotes: %w", err)
	}
	long, short := snap.View(p.long, p.req.Symbol), snap.View(p.short, p.req.Symbol)
	if long == nil || short == nil || !long.Ticker.Usable || !short.Ticker.Usable {
		return errors.New("the market has no usable quote on both venues")
	}
	spread := exitSpread(long.Ticker.Ticker, short.Ticker.Ticker)
	if other := exitSpread(short.Ticker.Ticker, long.Ticker.Ticker); other.GreaterThan(spread) {
		spread = other
		p.long, p.short = p.short, p.long
		p.req.Long, p.req.Short = p.long, p.short
	}
	if !spread.IsPositive() {
		return fmt.Errorf("the exit spread is %s%% either way round, so no stop-loss would be reached", spread.Round(4))
	}
	return nil
}

// rulesStopLoss enters with a stop-loss that is reached as soon as the position
// is there.
func (r *runner) rulesStopLoss(ctx context.Context, s *ruleRun) {
	s.limit(ctx, "stop-loss", RulesRequest{
		OpenRequest: OpenRequest{MaxHold: ruleLongHold, StopLoss: decimal.RequireFromString(ruleStop)},
	}, domain.CloseReasonExitStopLoss, "stop_loss", r.t.Auto, s.exitAbove)
}

// rulesMaxHold enters with a short max hold and waits for it.
func (r *runner) rulesMaxHold(ctx context.Context, s *ruleRun) {
	s.limit(ctx, "max hold", RulesRequest{OpenRequest: OpenRequest{MaxHold: ruleMaxHold}},
		domain.CloseReasonExitMaxHold, "max_hold", ruleMaxHold+r.t.Auto, nil)
}

// limit arms one chunk whose exit rules never hold and waits for the limit of
// its exit to close it. prepare, when there is one, runs before the arm.
func (s *ruleRun) limit(ctx context.Context, what string, req RulesRequest, reason domain.CloseReason, trigger string,
	timeout time.Duration, prepare func(context.Context) error) {
	r := s.r
	req.Enter, req.Exit, req.AtMaxHold = []string{alwaysFunding}, []string{neverExit}, domain.AtMaxHoldClose
	var (
		w   domain.WorkOrder
		pos domain.Position
	)
	if !s.step("closes on the "+what, func() error {
		if prepare != nil {
			if err := prepare(ctx); err != nil {
				return err
			}
		}
		var err error
		if w, err = s.armRules(ctx, s.of(1), req); err != nil {
			return fmt.Errorf("the deal was not armed: %w", err)
		}
		if w, err = r.ended(ctx, w.ID, timeout, string(reason)); err != nil {
			return err
		}
		if w.Progress.ExitTrigger != trigger {
			return fmt.Errorf("the exit was ended by %q, want %q", w.Progress.ExitTrigger, trigger)
		}
		pos, err = s.closedBy(ctx, w.PositionID, reason)
		return err
	}) {
		return
	}
	s.step("rebuilt from the log", func() error { return r.checkExecutionLog(ctx, w.ID, pos.ID, "open", "close") })
	s.closed(ctx, pos, 1, 2)
	s.recorded(ctx, pos, dealSays{end: string(reason), entryChunks: 1, exitChunks: 1, trigger: trigger})
}

// ---- the execution log -----------------------------------------------------------

// checkExecutionLog rebuilds what a work order did from the execution log, and
// holds it to the order and to the venue's orders of the position with these
// actions, which are those the order sent. A gap fails.
func (r *runner) checkExecutionLog(ctx context.Context, orderID, positionID string, actions ...string) error {
	w, err := r.env.Gembo.Rules(ctx, orderID)
	if err != nil {
		return err
	}
	_, orders, err := r.env.Gembo.Show(ctx, positionID)
	if err != nil {
		return fmt.Errorf("could not read the orders: %w", err)
	}
	var gaps []string
	// The record of an order's end is written after the end itself.
	err = r.until(ctx, logWait, r.t.Poll, func() (bool, error) {
		records, err := r.env.ExecutionLog()
		if err != nil {
			return false, fmt.Errorf("could not read the execution log: %w", err)
		}
		gaps = logGaps(records, w, orders, actions)
		return len(gaps) == 0, nil
	})
	if errors.Is(err, errTimeout) {
		return errors.New(strings.Join(gaps, "; "))
	}
	return err
}

// logGaps is what the records of an order do not say, or say otherwise than the
// order and the position's orders do.
func logGaps(records []execlog.Record, w domain.WorkOrder, orders []domain.ExchangeOrder, actions []string) []string {
	var (
		gaps       []string
		chunks     int
		ends       []execlog.End
		sent, done = map[string]bool{}, map[string]execlog.Order{}
	)
	gap := func(format string, args ...any) { gaps = append(gaps, fmt.Sprintf(format, args...)) }
	for _, rec := range records {
		if rec.OrderID != w.ID {
			continue
		}
		switch {
		case rec.Order != nil && rec.Order.Stage == execlog.StageSent:
			sent[rec.ClientOrderID] = true
		case rec.Order != nil && rec.Order.Stage == execlog.StageDone:
			done[rec.ClientOrderID] = *rec.Order
		case rec.Decided != nil && rec.Decided.Send:
			chunks++
		case rec.End != nil:
			ends = append(ends, *rec.End)
		}
	}

	known := map[string]bool{}
	for _, o := range orders {
		known[o.ClientOrderID] = true
		if !slices.Contains(actions, o.Action) {
			continue
		}
		got, ok := done[o.ClientOrderID]
		switch {
		case !sent[o.ClientOrderID]:
			gap("the %s %s order %s has no record of its sending", o.Action, o.Leg, o.ClientOrderID)
		case !ok:
			gap("the %s %s order %s has no record of how it ended", o.Action, o.Leg, o.ClientOrderID)
		case got.Outcome != execlog.OutcomeFilled || !got.Price.Valid:
			gap("the record of the %s %s order %s says %s with no price or fill", o.Action, o.Leg, o.ClientOrderID, got.Outcome)
		}
	}

	// What the records say was filled, by leg, going in and coming out.
	filled := map[string]decimal.Decimal{}
	for id, o := range done {
		if !known[id] {
			gap("a record of order %s, which the position does not have", id)
		}
		way := "open"
		if o.ReduceOnly {
			way = "close"
		}
		filled[way+" "+o.Leg] = filled[way+" "+o.Leg].Add(o.FilledBase)
	}
	for way, want := range map[string]decimal.Decimal{"open": w.Progress.EntryBaseQty, "close": w.Progress.ExitBaseQty} {
		if !slices.Contains(actions, way) {
			continue
		}
		for _, leg := range []string{"long", "short"} {
			if got := filled[way+" "+leg]; !near(got, want) {
				gap("the records add up to %s %s on the %s leg, the order to %s", got, way, leg, want)
			}
		}
	}

	if chunks != w.Chunks {
		gap("%d chunk(s) decided in the records, the order counts %d", chunks, w.Chunks)
	}
	if len(ends) != 1 {
		gap("%d records of the order's end, want 1", len(ends))
		return gaps
	}
	end, total := ends[0], w.Progress.EntryBaseQty
	if w.Phase == domain.WorkExit {
		total = w.Progress.ExitBaseQty
	}
	if end.Reason != w.EndReason || end.Chunks != w.Chunks || !near(end.Filled, total) {
		gap("the record of the end says %q, %d chunk(s) and %s filled; the order says %q, %d and %s",
			end.Reason, end.Chunks, end.Filled, w.EndReason, w.Chunks, total)
	}
	return gaps
}
