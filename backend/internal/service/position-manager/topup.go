package positionmanager

// Automatic margin top-up (issue #377, phase 3 of #348). Every topUpInterval the
// legs of the positions that opted in are looked at, apart from the risk
// watcher, which sends nothing. A leg that looks closer to liquidation than the
// position's trigger, on the figures already stored, is handed to a goroutine of
// its own that asks everything again under the account's lock, of the venue as it
// is now, and only then adds margin: what is expected to put the leg at the
// position's target, held to the guard's caps and to what the account holds free
// over the reserve. It goes the way an operator's transfer goes
// (margin_transfer.go): stored, claimed, sent once and looked for at the venue.
//
// It moves margin with nobody asking, real money, so it is off unless the
// server's margin_topup path and the position's opt-in are both on. The kill
// switch and the caps of opens do not apply: adding margin lowers risk.
//
// A leg that needs margin and is given none is told once for each reason
// (internal/pkg/margintopup). A transfer that may or may not have been made
// stops further ones on its leg until the operator has looked.

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/pkg/margintopup"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// topUpInterval is how often the legs of the opted positions are looked at.
	topUpInterval = 2 * time.Second
	// topUpReadTimeout bounds the reads of a venue made before a top-up.
	topUpReadTimeout = 10 * time.Second
	// topUpHoldBack is how long a leg that was given nothing is left before the
	// venue is asked again, and topUpLookAgain how long after a read that found
	// nothing to do.
	topUpHoldBack  = time.Minute
	topUpLookAgain = 15 * time.Second
	// topUpFaultEvery is how often a fault that lasts is logged again.
	topUpFaultEvery = time.Minute
)

// WithMarginTopUps tops up the legs of the positions that opted in, kept in s.
// It also needs the margin transfer store; without either nothing is topped up.
func WithMarginTopUps(s store.MarginTopUpStore) Option {
	return func(t *Trader) { t.topUps = s }
}

type topUpLeg struct{ positionID, leg string }

// topper looks at the legs and tops them up. busy and notBefore keep one
// goroutine to a leg at a time, and hold a leg back between reads of its venue;
// nothing in them decides an order, so a restart loses only the waiting.
type topper struct {
	t        *Trader
	logger   *slog.Logger
	now      func() time.Time
	interval time.Duration

	mu        sync.Mutex
	busy      map[topUpLeg]bool
	notBefore map[topUpLeg]time.Time
	loggedAt  map[string]time.Time
	wg        sync.WaitGroup
}

func newTopper(t *Trader) *topper {
	return &topper{
		t:         t,
		logger:    t.logger.With("component", "margin-top-up"),
		now:       time.Now,
		interval:  topUpInterval,
		busy:      map[topUpLeg]bool{},
		notBefore: map[topUpLeg]time.Time{},
		loggedAt:  map[string]time.Time{},
	}
}

// run checks every interval until ctx is cancelled, and waits for the top-ups
// under way: one that was sent is looked for and recorded.
func (u *topper) run(ctx context.Context) error {
	ticker := time.NewTicker(u.interval)
	defer ticker.Stop()
	defer u.wg.Wait()
	u.logger.Info("automatic margin top-up started", "interval", u.interval)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			u.check(ctx)
		}
	}
}

// check judges every leg of the opted positions on the figures stored, and
// starts a top-up of those that look under their trigger.
func (u *topper) check(ctx context.Context) {
	optIns, err := u.t.topUps.ListMarginTopUps(ctx)
	if err != nil {
		u.fault(ctx, "opt-ins", "list the positions to top up", err)
		return
	}
	if len(optIns) == 0 {
		return
	}
	positions, err := u.t.store.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen},
	})
	if err != nil {
		u.fault(ctx, "positions", "list positions", err)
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
	// Without what was told, a top-up would tell it again: the next check reads
	// it.
	states, err := u.t.topUps.ListMarginTopUpStates(ctx, ids)
	if err != nil {
		u.fault(ctx, "states", "read what was told of the legs", err)
		return
	}
	kept := make(map[topUpLeg]domain.MarginTopUpState, len(states))
	for _, s := range states {
		kept[topUpLeg{s.PositionID, s.Leg}] = s
	}

	for _, o := range optIns {
		p := byID[o.PositionID]
		if p == nil || p.UserID != o.UserID {
			continue
		}
		for _, side := range []string{"long", "short"} {
			key := topUpLeg{p.ID, side}
			if u.isBusy(key) {
				continue // its goroutine has the leg
			}
			leg := marginrisk.LegOf(p, side)
			if !leg.Held.BaseQty.IsPositive() || leg.Cross() {
				continue
			}
			u.quote(ctx, &leg, p.Symbol)
			price := leg.Price()
			// A leg whose distance is not known is the risk watcher's to tell of.
			if !price.Valid || !leg.LiquidationPrice.IsPositive() {
				continue
			}
			state, ok := kept[key]
			if !ok {
				state = domain.MarginTopUpState{PositionID: p.ID, UserID: p.UserID, Leg: side}
			}
			if marginrisk.DistanceTo(side, price.Decimal, leg.LiquidationPrice).GreaterThanOrEqual(o.TriggerPct) {
				u.observe(ctx, p, state, margintopup.Observation{}, domain.MarginBlockedEvent{})
				continue
			}
			if _, resizing := u.t.held.Load(p.ID); resizing || !u.start(key) {
				continue
			}
			u.wg.Add(1)
			go func() {
				defer u.wg.Done()
				defer u.done(key)
				// What is sent is looked for and recorded even while the process
				// is stopping.
				u.topUp(context.WithoutCancel(ctx), o, key, state)
			}()
		}
	}
}

// quote puts a usable quote of the side that would close the leg on it, and
// leaves the venue's mark alone without one.
func (u *topper) quote(ctx context.Context, leg *marginrisk.PositionLeg, symbol string) {
	if u.t.marketStore == nil {
		return
	}
	q, err := u.t.marketStore.GetTicker(ctx, leg.ExchangeID, symbol)
	if err == nil && q != nil && q.CheckUsable(u.now(), u.t.quality) == nil {
		leg.Quoted(q)
	}
}

// topUp asks everything again of one leg, under its account's lock and of the
// venue as it is now, and adds margin when that is right.
func (u *topper) topUp(ctx context.Context, o domain.MarginTopUp, key topUpLeg, state domain.MarginTopUpState) {
	t := u.t
	p, err := t.store.GetPosition(ctx, o.UserID, key.positionID)
	if err != nil {
		u.fault(ctx, "position", "read a position", err)
		return
	}
	if p == nil {
		return
	}
	leg := marginrisk.LegOf(p, key.leg)
	// Another transfer of the account is under way: the next check comes back.
	unlock, ok := t.tryLockAccount(leg.CredentialID)
	if !ok {
		return
	}
	defer unlock()
	if _, resizing := t.held.Load(p.ID); resizing ||
		(p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen) {
		return
	}

	transfers, err := t.margins.ListMarginTransfers(ctx, o.UserID, p.ID)
	if err != nil {
		u.fault(ctx, "transfers", "read a position's margin transfers", err)
		return
	}
	for _, m := range transfers {
		if m.Leg == key.leg && m.State.InFlight() {
			return
		}
	}
	if unknown := domain.UnresolvedTransfer(transfers, key.leg); unknown != nil && unknown.RequestedAt.After(o.SetAt) {
		u.blocked(ctx, p, key, state, domain.TopUpUnknownTransfer, domain.MarginBlockedEvent{})
		return
	}
	ended, failures := transferHistory(transfers, key.leg)
	if wait := margintopup.Wait(ended, failures, u.now()); wait > 0 {
		u.holdBack(key, min(wait, topUpHoldBack))
		return
	}

	// Everything that needs no venue is asked first.
	room, err := t.guard.TopUpRoom(ctx, p.ID, key.leg, leg.CredentialID)
	if err != nil {
		u.blocked(ctx, p, key, state, topUpBlockOf(err), domain.MarginBlockedEvent{Detail: err.Error()})
		return
	}
	if b := margintopup.Room(room).Capped(); b != "" {
		u.blocked(ctx, p, key, state, b, domain.MarginBlockedEvent{})
		return
	}

	unreadable := func(err error) {
		u.blocked(ctx, p, key, state, domain.TopUpUnreadable, domain.MarginBlockedEvent{Detail: redacted(err)})
	}
	exch, err := t.marginExchange(ctx, p, key.leg)
	if err != nil {
		unreadable(err)
		return
	}
	contractSize, err := t.marginContractSize(ctx, p, &domain.MarginTransfer{Leg: key.leg, ExchangeID: leg.ExchangeID})
	if err != nil {
		unreadable(err)
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, topUpReadTimeout)
	defer cancel()
	pos, err := exch.FetchPosition(readCtx, p.Symbol)
	if err != nil {
		unreadable(err)
		return
	}
	readAt := u.now().UTC()
	// The venue holds nothing: the position's own records will say so.
	if pos == nil || !pos.Contracts.IsPositive() {
		u.holdBack(key, topUpLookAgain)
		return
	}
	if pos.MarginMode == "cross" {
		u.blocked(ctx, p, key, state, domain.TopUpCrossMargin, domain.MarginBlockedEvent{})
		return
	}
	fresh := marginrisk.PositionLeg{Leg: marginrisk.Leg{
		Side: key.leg, LiquidationPrice: pos.LiquidationPrice, MarkPrice: pos.MarkPrice, ReadAt: &readAt,
	}, ExchangeID: leg.ExchangeID}
	u.quote(ctx, &fresh, p.Symbol)
	price := fresh.Price()
	if !price.Valid || !fresh.LiquidationPrice.IsPositive() {
		unreadable(errors.New("the venue's position states no liquidation price or no price"))
		return
	}
	distance := marginrisk.DistanceTo(key.leg, price.Decimal, fresh.LiquidationPrice)
	if distance.GreaterThanOrEqual(o.TriggerPct) {
		u.observe(ctx, p, state, margintopup.Observation{}, domain.MarginBlockedEvent{})
		u.holdBack(key, topUpLookAgain)
		return
	}
	facts := domain.MarginBlockedEvent{DistancePct: decimal.NewNullDecimal(distance)}
	need, err := marginrisk.Needed(fresh.Leg, marginrisk.Held{
		BaseQty: pos.Contracts.Mul(contractSize), Collateral: pos.Collateral,
		MaintenanceMargin: pos.MaintenanceMargin, Notional: pos.Notional,
	}, o.TargetPct)
	if err != nil {
		facts.Detail = err.Error()
		u.blocked(ctx, p, key, state, domain.TopUpNoEstimate, facts)
		return
	}
	facts.Needed = decimal.NewNullDecimal(need)
	balances, err := exch.FetchBalance(readCtx)
	if err != nil {
		facts.Detail = redacted(err)
		u.blocked(ctx, p, key, state, domain.TopUpUnreadable, facts)
		return
	}
	coin := pnl.SettleCurrency(leg.ExchangeID, p.Symbol)
	free := freeOf(balances, coin)
	amount, block := margintopup.Amount(need, margintopup.Room(room), free)
	if block != "" {
		u.blocked(ctx, p, key, state, block, facts)
		return
	}
	side := domain.PositionSideLong
	if key.leg == "short" {
		side = domain.PositionSideShort
	}
	sendCtx, err := t.guard.ApproveTopUp(ctx, orderguard.TopUp{
		PositionID: p.ID, Leg: key.leg, CredentialID: leg.CredentialID, Venue: leg.ExchangeID,
		Symbol: p.Symbol, Side: side, Amount: amount, Free: free,
	})
	if err != nil {
		facts.Detail = err.Error()
		u.blocked(ctx, p, key, state, topUpBlockOf(err), facts)
		return
	}

	m := domain.MarginTransfer{
		UserID: p.UserID, PositionID: p.ID, Leg: key.leg, ExchangeID: leg.ExchangeID,
		CredentialID: leg.CredentialID, Coin: coin, Amount: amount, Source: domain.MarginByAutoTopUp,
	}
	err = t.margins.CreateMarginTransfer(sendCtx, &m)
	if errors.Is(err, store.ErrMarginTransferInFlight) {
		return // the operator asked for one meanwhile
	}
	if err != nil {
		u.fault(ctx, "create", "store an automatic top-up", err)
		return
	}
	u.logger.Info("adding margin", "position_id", p.ID, "transfer_id", m.ID, "leg", m.Leg, "amount", amount,
		"distance_pct", distance, "trigger_pct", o.TriggerPct, "target_pct", o.TargetPct)
	t.appendEvents(sendCtx, t.event(sendCtx, p, domain.EventMarginRequest,
		domain.MarginEvent{TransferID: m.ID, Leg: m.Leg, Amount: amount, Auto: true}))
	u.observe(ctx, p, state, margintopup.Observation{Needs: true}, facts)

	before := &domain.MarginFigures{
		ReadAt: readAt, Contracts: pos.Contracts, Collateral: pos.Collateral, UnrealizedPnL: pos.UnrealizedPnL,
		LiquidationPrice: pos.LiquidationPrice, MarkPrice: pos.MarkPrice,
	}
	// What did not go through is recorded on the transfer and told of by it.
	if err := t.sendTransfer(sendCtx, exch, p, &m, before, contractSize); err != nil {
		u.logger.Warn("automatic top-up", "position_id", p.ID, "transfer_id", m.ID, "error", redacted(err))
	}
}

// transferHistory is what a leg's past transfers, newest first, say of the next:
// when the last one finished, and how many automatic ones have failed since one
// that did not.
func transferHistory(transfers []domain.MarginTransfer, leg string) (ended *time.Time, failures int) {
	counting := true
	for _, m := range transfers {
		if m.Leg != leg {
			continue
		}
		if ended == nil {
			ended = m.FinishedAt
		}
		switch {
		case !counting:
		case m.State != domain.MarginTransferFailed:
			counting = false
		case m.Source == domain.MarginByAutoTopUp:
			failures++
		}
	}
	return ended, failures
}

// topUpBlockOf is why the guard refused, as it is told.
func topUpBlockOf(err error) domain.TopUpBlock {
	r, ok := orderguard.AsRefusal(err)
	if !ok {
		return domain.TopUpRefused
	}
	switch r.Rule {
	case orderguard.RuleDryRun:
		return domain.TopUpDryRun
	case orderguard.RuleModeOff, orderguard.RulePathOff, orderguard.RuleReadOnly:
		return domain.TopUpOff
	case orderguard.RuleCapNotSet:
		return domain.TopUpCapsNotSet
	case orderguard.RuleTopUpLegDay:
		return domain.TopUpLegCap
	case orderguard.RuleTopUpAccountDay:
		return domain.TopUpAccountCap
	case orderguard.RuleTopUpReserve:
		return domain.TopUpNoBalance
	}
	return domain.TopUpRefused
}

// blocked is a leg that needs margin and is given none: it is left for a while,
// and told of when it is news.
func (u *topper) blocked(ctx context.Context, p *domain.Position, key topUpLeg, state domain.MarginTopUpState,
	why domain.TopUpBlock, facts domain.MarginBlockedEvent) {
	u.holdBack(key, topUpHoldBack)
	u.logger.Warn("margin needed and not added", "position_id", p.ID, "leg", key.leg, "reason", why,
		"detail", facts.Detail)
	u.observe(ctx, p, state, margintopup.Observation{Needs: true, Block: why}, facts)
}

// observe keeps what was seen of a leg, and tells what is news in the same
// write.
func (u *topper) observe(ctx context.Context, p *domain.Position, before domain.MarginTopUpState,
	seen margintopup.Observation, facts domain.MarginBlockedEvent) {
	after, tell := margintopup.Step(before, seen, u.now().UTC())
	if !margintopup.Changed(before, after) {
		return
	}
	var events []domain.DealEvent
	if tell {
		facts.Leg, facts.Reason = after.Leg, seen.Block
		events = append(events, u.t.event(orderguard.WithPath(ctx, orderguard.PathMarginTopUp), p,
			domain.EventMarginBlocked, facts))
	}
	if err := u.t.topUps.SaveMarginTopUpState(ctx, after, events...); err != nil {
		u.fault(ctx, "save", "keep what was seen of a leg", err)
	}
}

func (u *topper) isBusy(key topUpLeg) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.busy[key]
}

// start takes a leg for one goroutine, unless it is taken or held back.
func (u *topper) start(key topUpLeg) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.busy[key] || u.now().Before(u.notBefore[key]) {
		return false
	}
	u.busy[key] = true
	return true
}

func (u *topper) done(key topUpLeg) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.busy, key)
}

func (u *topper) holdBack(key topUpLeg, d time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.notBefore[key] = u.now().Add(d)
}

// fault logs a fault, at most once every topUpFaultEvery while it lasts.
func (u *topper) fault(ctx context.Context, key, what string, err error) {
	if ctx.Err() != nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if at, ok := u.loggedAt[key]; ok && u.now().Sub(at) < topUpFaultEvery {
		return
	}
	u.loggedAt[key] = u.now()
	u.logger.Warn("automatic margin top-up: "+what, "error", redacted(err))
}
