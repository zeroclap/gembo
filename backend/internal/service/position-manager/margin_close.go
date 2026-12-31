package positionmanager

// Closing in time (issue #379, phase 4 of #348). Every marginCloseInterval the
// legs of the positions that opted in are looked at, apart from the risk watcher,
// which sends nothing, and from the automatic top-up, which only adds margin. A
// leg that looks to be at its position's level, on the figures already stored and
// a quote, or whose figures are old or were never read, is handed to a goroutine
// that asks its venue now. A leg that the venue's figures put at the level closes
// the position: both legs, by the close any request makes (executeClose), under
// the close reason liquidation_risk. The request is marked here and carried out
// by the executor before anything it has not started, also between the portions
// of a stepped open (closeUrgent).
//
// It sends orders with nobody asking, real money, so it is off unless the
// server's margin_close path and the position's opt-in are both on. What it
// sends only reduces, so neither the kill switch nor a cap holds it back. It
// does not wait for the position feed: the venue is read for every decision, as
// for a top-up (topup.go).
//
// What it never does: close on a figure that is not known, or close one leg of a
// pair by itself. A position that does not hold both legs, or whose other leg
// cannot be read, is left as it is, and the user is told once
// (internal/pkg/marginclose). A close that did not complete is not sent again.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/marginclose"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const (
	// marginCloseInterval is how often the legs of the opted positions are looked
	// at.
	marginCloseInterval = 2 * time.Second
	// marginCloseReadTimeout bounds a read of a venue.
	marginCloseReadTimeout = 10 * time.Second
	// marginCloseLookAgain is how long after a read that found nothing to do, or
	// that could not be made, a leg's venue is asked again.
	marginCloseLookAgain = 5 * time.Second
	// marginCloseFaultEvery is how often a fault that lasts is logged again.
	marginCloseFaultEvery = time.Minute
	// urgentCloses is how many closes for liquidation risk can wait for the
	// executor. One that finds no room is asked for as any close is.
	urgentCloses = 256
)

// WithMarginCloses closes the positions that opted in, kept in s, before a venue
// takes one of their legs. Without it nothing is closed for liquidation risk.
func WithMarginCloses(s store.MarginCloseStore) Option {
	return func(t *Trader) { t.closes = s }
}

// urgentClose is a close for liquidation risk that the executor has to carry out.
type urgentClose struct {
	userID, positionID string
	decidedAt          time.Time
}

// closeUrgent carries out the closes for liquidation risk that are waiting. Only
// the executor goroutine calls it: between the requests it takes, and between the
// portions of a stepped open, so that no such close waits for all of them.
func (t *Trader) closeUrgent() {
	// The executor's own context: what a running open carries, its path and its
	// approval above all, is not the close's.
	ctx := t.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	// A process that is stopping leaves the position closing, and the next start
	// takes it up.
	for ctx.Err() == nil {
		select {
		case u := <-t.urgent:
			t.executeMarginClose(ctx, u)
		default:
			return
		}
	}
}

// executeMarginClose closes a position that was marked for liquidation risk, and
// records its orders in the execution log.
func (t *Trader) executeMarginClose(ctx context.Context, u urgentClose) {
	p, err := t.store.GetPosition(ctx, u.userID, u.positionID)
	if err != nil {
		t.logger.Error("close for liquidation risk: read the position", "position_id", u.positionID, "error", err)
		return
	}
	if p == nil || p.Status != domain.PositionStatusClosing {
		return
	}
	ctx = withWork(ctx, &domain.WorkOrder{
		UserID: p.UserID, DealID: p.DealID, PositionID: p.ID, Symbol: p.Symbol, Phase: domain.WorkExit,
		LongExchangeID: p.LongExchangeID, ShortExchangeID: p.ShortExchangeID,
	}, 0, u.decidedAt)
	if err := t.executeClose(ctx, u.userID, u.positionID); err != nil {
		t.logUnfinished(ctx, "close for liquidation risk failed", u.positionID, err)
	}
}

// riskLeg names one leg of a position.
type riskLeg struct{ positionID, leg string }

// closer looks at the legs and asks for the closes. busy, notBefore and
// quoteSince only pace what is read; nothing in them decides an order, so a
// restart loses only the waiting.
type closer struct {
	t        *Trader
	logger   *slog.Logger
	now      func() time.Time
	interval time.Duration

	mu        sync.Mutex
	busy      map[string]bool // by position
	notBefore map[riskLeg]time.Time
	// quoteSince is since when a leg has been at its level by a quote alone.
	quoteSince map[riskLeg]time.Time
	loggedAt   map[string]time.Time
	accounts   map[string]*sync.Mutex // one read at a time through a credential's client
	wg         sync.WaitGroup
}

func newCloser(t *Trader) *closer {
	return &closer{
		t:          t,
		logger:     t.logger.With("component", "margin-close"),
		now:        time.Now,
		interval:   marginCloseInterval,
		busy:       map[string]bool{},
		notBefore:  map[riskLeg]time.Time{},
		quoteSince: map[riskLeg]time.Time{},
		loggedAt:   map[string]time.Time{},
		accounts:   map[string]*sync.Mutex{},
	}
}

// run checks every interval until ctx is cancelled, and waits for the checks
// under way.
func (c *closer) run(ctx context.Context) error {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	defer c.wg.Wait()
	c.logger.Info("closing in time started", "interval", c.interval)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			c.check(ctx)
		}
	}
}

// check judges every leg of the opted positions on the figures stored, and has
// the venue asked about those that look to be at their level.
func (c *closer) check(ctx context.Context) {
	optIns, err := c.t.closes.ListMarginCloses(ctx)
	if err != nil {
		c.fault(ctx, "opt-ins", "list the positions to close in time", err)
		return
	}
	if len(optIns) == 0 {
		return
	}
	positions, err := c.t.store.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen},
	})
	if err != nil {
		c.fault(ctx, "positions", "list positions", err)
		return
	}
	byID := make(map[string]*domain.Position, len(positions))
	for i := range positions {
		byID[positions[i].ID] = &positions[i]
	}
	ids := make([]string, len(optIns))
	for i := range optIns {
		ids[i] = optIns[i].PositionID
	}
	// Without what was told, it would be told again: the next check reads it.
	states, err := c.t.closes.ListMarginCloseStates(ctx, ids)
	if err != nil {
		c.fault(ctx, "states", "read what was told of the legs", err)
		return
	}
	kept := make(map[riskLeg]domain.MarginCloseState, len(states))
	for _, s := range states {
		kept[riskLeg{s.PositionID, s.Leg}] = s
	}

	for _, o := range optIns {
		p := byID[o.PositionID]
		if p == nil || p.UserID != o.UserID || c.isBusy(p.ID) {
			continue
		}
		var ask []string
		for _, side := range []string{"long", "short"} {
			key := riskLeg{p.ID, side}
			leg := marginrisk.LegOf(p, side)
			if !leg.Held.BaseQty.IsPositive() {
				continue
			}
			c.t.quoteLeg(ctx, &leg, p.Symbol, c.now())
			judged := marginclose.Judge(leg.Leg, o.ClosePct)
			old := leg.ReadAt == nil || c.now().Sub(*leg.ReadAt) > marginrisk.MaxFiguresAge
			switch {
			// Old figures say nothing either way, so the venue is asked.
			case old || judged.Standing == marginclose.Due:
				if c.ready(key) {
					ask = append(ask, side)
				}
			case judged.Standing == marginclose.Clear:
				c.forgetQuote(key)
				c.observe(ctx, p, o, stateOf(kept, p, side), false, "", domain.MarginCloseBlockedEvent{})
			}
		}
		if len(ask) == 0 {
			continue
		}
		if _, changing := c.t.held.Load(p.ID); changing || !c.start(p.ID) {
			continue
		}
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			defer c.done(o.PositionID)
			c.judge(ctx, o, ask, kept)
		}()
	}
}

func stateOf(kept map[riskLeg]domain.MarginCloseState, p *domain.Position, leg string) domain.MarginCloseState {
	if s, ok := kept[riskLeg{p.ID, leg}]; ok {
		return s
	}
	return domain.MarginCloseState{PositionID: p.ID, UserID: p.UserID, Leg: leg}
}

// quoteLeg puts a usable quote of the side that would close the leg on it, and
// leaves the venue's mark alone without one.
func (t *Trader) quoteLeg(ctx context.Context, leg *marginrisk.PositionLeg, symbol string, now time.Time) {
	if t.marketStore == nil {
		return
	}
	q, err := t.marketStore.GetTicker(ctx, leg.ExchangeID, symbol)
	if err == nil && q != nil && q.CheckUsable(now, t.quality) == nil {
		leg.Quoted(q)
	}
}

// venueLeg is one leg as its venue states it now.
type venueLeg struct {
	leg  marginrisk.PositionLeg
	held bool // the venue holds contracts of it
}

// read asks a leg's venue for the position, with a client that can send nothing.
func (c *closer) read(ctx context.Context, p *domain.Position, side string) (venueLeg, error) {
	leg := marginrisk.LegOf(p, side)
	lock := c.account(leg.CredentialID)
	lock.Lock()
	defer lock.Unlock()
	exch, err := c.t.legExchange(ctx, p, side, c.t.closeReaders, nil)
	if err != nil {
		return venueLeg{}, fmt.Errorf("%s exchange: %w", side, err)
	}
	readCtx, cancel := context.WithTimeout(ctx, marginCloseReadTimeout)
	defer cancel()
	pos, err := exch.FetchPosition(readCtx, p.Symbol)
	if err != nil {
		return venueLeg{}, fmt.Errorf("read the %s leg: %w", side, err)
	}
	readAt := c.now().UTC()
	out := venueLeg{leg: marginrisk.PositionLeg{
		Leg: marginrisk.Leg{Side: side, ReadAt: &readAt}, ExchangeID: leg.ExchangeID, CredentialID: leg.CredentialID,
	}}
	if pos != nil && pos.Contracts.IsPositive() {
		out.held = true
		out.leg.LiquidationPrice, out.leg.MarkPrice = pos.LiquidationPrice, pos.MarkPrice
		c.t.quoteLeg(ctx, &out.leg, p.Symbol, c.now())
	}
	return out, nil
}

// dueLeg is a leg that the venue's figures put at its level.
type dueLeg struct {
	side   string
	judged marginclose.Judgment
}

// judge asks the venues about the legs that looked to be at their level, and
// closes the position when one of them is.
func (c *closer) judge(ctx context.Context, o domain.MarginClose, sides []string, kept map[riskLeg]domain.MarginCloseState) {
	t := c.t
	p, err := t.store.GetPosition(ctx, o.UserID, o.PositionID)
	if err != nil {
		c.fault(ctx, "position", "read a position", err)
		return
	}
	if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) {
		return
	}
	var transfers []domain.MarginTransfer
	if t.margins != nil {
		if transfers, err = t.margins.ListMarginTransfers(ctx, o.UserID, p.ID); err != nil {
			c.fault(ctx, "transfers", "read a position's margin transfers", err)
			return
		}
	}

	reads := map[string]venueLeg{}
	var due []dueLeg
	for _, side := range sides {
		key := riskLeg{p.ID, side}
		// Margin that is on its way may be what puts the leg out of reach.
		if slices.ContainsFunc(transfers, func(m domain.MarginTransfer) bool {
			return m.Leg == side && m.State.InFlight() && c.now().Sub(m.RequestedAt) < marginclose.TransferGrace
		}) {
			continue
		}
		r, err := c.read(ctx, p, side)
		if err != nil {
			c.holdBack(key, marginCloseLookAgain)
			// Only a leg that looked due is told of: a venue that cannot be read
			// while a leg is far is the risk watcher's to warn about.
			stored := marginrisk.LegOf(p, side)
			t.quoteLeg(ctx, &stored, p.Symbol, c.now())
			if was := marginclose.Judge(stored.Leg, o.ClosePct); was.Standing == marginclose.Due {
				c.observe(ctx, p, o, stateOf(kept, p, side), true, domain.CloseBlockUnreadable,
					domain.MarginCloseBlockedEvent{DistancePct: was.DistancePct, Detail: redacted(err)})
			}
			continue
		}
		reads[side] = r
		// A venue that holds nothing of the leg is the position feed's to act on.
		if !r.held {
			c.holdBack(key, marginCloseLookAgain)
			continue
		}
		judged := marginclose.Judge(r.leg.Leg, o.ClosePct)
		switch judged.Standing {
		case marginclose.Due:
			if !judged.ByMark && !c.seenByQuote(key) {
				continue // looked at again after marginclose.ConfirmFor
			}
			due = append(due, dueLeg{side, judged})
		case marginclose.Clear:
			c.forgetQuote(key)
			c.holdBack(key, marginCloseLookAgain)
			c.observe(ctx, p, o, stateOf(kept, p, side), false, "", domain.MarginCloseBlockedEvent{})
		default:
			c.holdBack(key, marginCloseLookAgain)
		}
	}
	if len(due) == 0 {
		return
	}
	nearest := slices.MinFunc(due, func(a, b dueLeg) int {
		return a.judged.DistancePct.Decimal.Cmp(b.judged.DistancePct.Decimal)
	})
	c.close(ctx, o, p, nearest, reads, stateOf(kept, p, nearest.side))
}

// close asks for the close of a position whose leg is at its level, or says why
// it cannot.
func (c *closer) close(ctx context.Context, o domain.MarginClose, p *domain.Position, due dueLeg,
	reads map[string]venueLeg, state domain.MarginCloseState) {
	t := c.t
	key := riskLeg{p.ID, due.side}
	facts := domain.MarginCloseBlockedEvent{DistancePct: due.judged.DistancePct}
	blocked := func(why domain.CloseBlock, detail string) {
		c.holdBack(key, marginCloseLookAgain)
		facts.Detail = detail
		c.logger.Warn("due to be closed for liquidation risk and not", "position_id", p.ID, "leg", due.side,
			"distance_pct", due.judged.DistancePct.Decimal, "close_pct", o.ClosePct, "reason", why, "detail", detail)
		c.observe(ctx, p, o, state, true, why, facts)
	}

	pathCtx := orderguard.WithPath(ctx, orderguard.PathMarginClose)
	if err := t.guard.AllowReduce(pathCtx); err != nil {
		blocked(closeBlockOf(err), err.Error())
		return
	}
	if p.CloseReason == domain.CloseReasonFailed {
		blocked(domain.CloseBlockCloseFailed, "")
		return
	}
	if !holdsBoth(p) {
		blocked(domain.CloseBlockOneLeg, "")
		return
	}
	// The other leg is read too: a close of one leg alone would leave the other
	// with no hedge.
	other := "long"
	if due.side == "long" {
		other = "short"
	}
	r, ok := reads[other]
	if !ok {
		var err error
		if r, err = c.read(ctx, p, other); err != nil {
			blocked(domain.CloseBlockUnreadable, redacted(err))
			return
		}
	}
	if !r.held {
		blocked(domain.CloseBlockOneLeg, fmt.Sprintf("the venue holds nothing of the %s leg", other))
		return
	}

	// The reactor and size changes write positions too. Write to the position as
	// it is now, not as it was read.
	t.reactMu.Lock()
	defer t.reactMu.Unlock()
	if _, changing := t.held.Load(p.ID); changing {
		return
	}
	p, err := t.store.GetPosition(ctx, o.UserID, p.ID)
	if err != nil {
		c.fault(ctx, "position", "read a position to close", err)
		return
	}
	if p == nil || (p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) ||
		p.CloseReason == domain.CloseReasonFailed || !holdsBoth(p) {
		return
	}
	now := c.now().UTC()
	snapshot := c.snapshot(ctx, p, now, due.judged.DistancePct.Decimal, o.ClosePct)
	p.Status, p.CloseReason = domain.PositionStatusClosing, domain.CloseReasonLiquidationRisk
	requested := t.event(pathCtx, p, domain.EventCloseRequested,
		domain.CloseRequestedEvent{Reason: p.CloseReason, Exit: &snapshot})
	if err := t.store.UpdatePosition(ctx, p, requested); err != nil {
		c.fault(ctx, "close", "mark a position closing", err)
		return
	}
	c.logger.Warn("closing a position for liquidation risk", "position_id", p.ID, "symbol", p.Symbol,
		"leg", due.side, "distance_pct", due.judged.DistancePct.Decimal, "close_pct", o.ClosePct)
	at := reads[due.side].leg
	c.log(p, o, due.side, "", due.judged.DistancePct, &at)
	if t.redis != nil {
		t.redis.Publish(ctx, rediskey.UserPositionUpdates(p.UserID), p.ID)
	}
	select {
	case t.urgent <- urgentClose{userID: p.UserID, positionID: p.ID, decidedAt: now}:
	default:
		if t.redis != nil {
			t.redis.Publish(ctx, rediskey.UserPositionClosing(p.UserID), p.ID)
		}
	}
}

// holdsBoth reports whether the position's records hold contracts on both legs.
func holdsBoth(p *domain.Position) bool {
	return legContracts(p, "long").IsPositive() && legContracts(p, "short").IsPositive()
}

// snapshot is what was seen when the close was decided.
func (c *closer) snapshot(ctx context.Context, p *domain.Position, at time.Time, distance, level decimal.Decimal) domain.ExitSnapshot {
	s := domain.ExitSnapshot{TakenAt: at, Source: domain.ExitInHand,
		Trigger: &domain.ExitTrigger{Rule: domain.TriggerLiquidationRisk, Observed: distance, Threshold: level}}
	if c.t.marketStore == nil {
		s.Unavailable = "no market data"
		return s
	}
	long, err := c.t.marketStore.GetTicker(ctx, p.LongExchangeID, p.Symbol)
	short, shortErr := c.t.marketStore.GetTicker(ctx, p.ShortExchangeID, p.Symbol)
	if err = errors.Join(err, shortErr); err == nil {
		var spread decimal.Decimal
		if spread, err = domain.ExitSpreadPct(long, short, at, c.t.quality); err == nil {
			s.ExitSpreadPct = decimal.NewNullDecimal(spread)
			return s
		}
	}
	s.Unavailable = err.Error()
	return s
}

// closeBlockOf is why the guard refused, as it is told.
func closeBlockOf(err error) domain.CloseBlock {
	r, ok := orderguard.AsRefusal(err)
	if !ok {
		return domain.CloseBlockRefused
	}
	switch r.Rule {
	case orderguard.RuleDryRun:
		return domain.CloseBlockDryRun
	case orderguard.RuleModeOff, orderguard.RulePathOff, orderguard.RuleReadOnly:
		return domain.CloseBlockOff
	}
	return domain.CloseBlockRefused
}

// observe keeps what was seen of a leg, and tells what is news in the same write.
func (c *closer) observe(ctx context.Context, p *domain.Position, o domain.MarginClose, before domain.MarginCloseState,
	due bool, block domain.CloseBlock, facts domain.MarginCloseBlockedEvent) {
	after, tell := marginclose.Step(before, due, block, c.now().UTC())
	if !marginclose.Changed(before, after) {
		return
	}
	var events []domain.DealEvent
	if tell {
		facts.Leg, facts.Reason, facts.ClosePct = after.Leg, block, decimal.NewNullDecimal(o.ClosePct)
		events = append(events, dealevent.New(p, domain.EventMarginCloseBlocked,
			actorFrom(orderguard.WithPath(ctx, orderguard.PathMarginClose)), facts))
	}
	if err := c.t.closes.SaveMarginCloseState(ctx, after, events...); err != nil {
		c.fault(ctx, "save", "keep what was seen of a leg", err)
		return
	}
	if !tell {
		return
	}
	c.log(p, o, after.Leg, block, facts.DistancePct, nil)
	// What would have been sent is recorded, as for every order in dry_run.
	if block == domain.CloseBlockDryRun {
		c.t.recordDryRun(ctx, closeIntents(p))
	}
}

// log records a decision in the execution log: that the position is closed, or,
// with block, why it is not. leg is what was read of the leg, when it was.
func (c *closer) log(p *domain.Position, o domain.MarginClose, side string, block domain.CloseBlock,
	distance decimal.NullDecimal, leg *marginrisk.PositionLeg) {
	d := &execlog.MarginClose{
		Leg: side, Send: block == "", Reason: string(block), DistancePct: distance, LevelPct: o.ClosePct,
	}
	if leg != nil {
		number := func(v decimal.Decimal) decimal.NullDecimal {
			if !v.IsPositive() {
				return decimal.NullDecimal{}
			}
			return decimal.NewNullDecimal(v)
		}
		d.MarkPrice, d.Quote, d.LiquidationPrice = number(leg.MarkPrice), number(leg.Quote), number(leg.LiquidationPrice)
		d.ReadAt = leg.ReadAt
	}
	c.t.executions.Write(execlog.Record{
		Kind: execlog.KindMarginClose, Side: execlog.SideExit, DealID: p.DealID, PositionID: p.ID,
		Symbol: p.Symbol, LongExchange: p.LongExchangeID, ShortExchange: p.ShortExchangeID,
		Mode: string(c.t.guard.Mode()), MarginClose: d,
	})
}

// seenByQuote reports whether a leg that only a quote puts at its level has been
// there long enough to act on.
func (c *closer) seenByQuote(key riskLeg) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	since, ok := c.quoteSince[key]
	if !ok {
		c.quoteSince[key] = c.now()
		return false
	}
	return c.now().Sub(since) >= marginclose.ConfirmFor
}

func (c *closer) forgetQuote(key riskLeg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.quoteSince, key)
}

func (c *closer) account(credentialID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.accounts[credentialID]
	if m == nil {
		m = &sync.Mutex{}
		c.accounts[credentialID] = m
	}
	return m
}

func (c *closer) isBusy(positionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.busy[positionID]
}

// start takes a position for one goroutine, unless one has it.
func (c *closer) start(positionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy[positionID] {
		return false
	}
	c.busy[positionID] = true
	return true
}

func (c *closer) done(positionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.busy, positionID)
}

// ready reports whether a leg is not held back between reads of its venue.
func (c *closer) ready(key riskLeg) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.now().Before(c.notBefore[key])
}

func (c *closer) holdBack(key riskLeg, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notBefore[key] = c.now().Add(d)
}

// fault logs a fault, at most once every marginCloseFaultEvery while it lasts.
func (c *closer) fault(ctx context.Context, key, what string, err error) {
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if at, ok := c.loggedAt[key]; ok && c.now().Sub(at) < marginCloseFaultEvery {
		return
	}
	c.loggedAt[key] = c.now()
	c.logger.Warn("closing in time: "+what, "error", redacted(err))
}
