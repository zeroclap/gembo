package positionmanager

// The events position-manager leaves on a deal's timeline (issue #210). A
// transition is recorded where the position's row is written: the writer passes
// the events to the write it already makes, which stores both in one statement
// (store.PositionStore.UpdatePosition). Only what changes no column of the
// position is appended on its own: a hold or release of the feed gate, and what
// startup learns of an order whose result was unknown.

import (
	"context"
	"slices"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// actorFrom says who is acting, from the order paths ctx comes from.
func actorFrom(ctx context.Context) domain.Actor {
	a := domain.Actor{Kind: domain.ActorPositionManager}
	paths := orderguard.Paths(ctx)
	if len(paths) == 0 {
		return a
	}
	path := paths[len(paths)-1]
	switch {
	case slices.Contains(paths, orderguard.PathReconcile):
		a.Kind = domain.ActorReconcile
		if path == orderguard.PathOperator {
			path = orderguard.PathReconcile // reconciliation retrying a close
		}
	case path == orderguard.PathAutoClose, path == orderguard.PathRebalance:
		a.Kind = domain.ActorReactor
	case path == orderguard.PathSpreadMonitor:
		a.Kind = domain.ActorSpreadMonitor
	case path == orderguard.PathArmedEntry, path == orderguard.PathExitOrder:
		a.Kind = domain.ActorStrategy
	}
	a.Path = string(path)
	return a
}

// event is an event of p by whoever ctx says is acting.
func (t *Trader) event(ctx context.Context, p *domain.Position, kind domain.DealEventKind, payload any) domain.DealEvent {
	return dealevent.New(p, kind, actorFrom(ctx), payload)
}

// rollbackEvent is what undoing one leg of an open left.
func (t *Trader) rollbackEvent(ctx context.Context, p *domain.Position, leg, outcome string, cause error) domain.DealEvent {
	actor := actorFrom(ctx)
	actor.Kind = domain.ActorRollback
	e := domain.RollbackEvent{Leg: leg, Outcome: outcome}
	if cause != nil {
		e.Error = cause.Error()
	}
	return dealevent.New(p, domain.EventRollback, actor, e)
}

// notSent is something that was not sent, and why.
func (t *Trader) notSent(ctx context.Context, p *domain.Position, what string, rule domain.NotSentRule, why error) domain.DealEvent {
	return t.event(ctx, p, domain.EventNotSent, domain.NotSentEvent{What: what, Rule: rule, Detail: why.Error()})
}

// sentOrder is an order's record and how sending it went.
type sentOrder struct {
	rec *domain.ExchangeOrder
	err error
}

// unknownOrders is an order_unknown event for each order whose result is unknown.
func (t *Trader) unknownOrders(ctx context.Context, p *domain.Position, orders ...sentOrder) []domain.DealEvent {
	var events []domain.DealEvent
	for _, o := range orders {
		if o.err == nil || !isUnknown(o.err) {
			continue
		}
		events = append(events, t.event(ctx, p, domain.EventOrderUnknown, domain.OrderEvent{
			ClientOrderID: o.rec.ClientOrderID, Outcome: domain.OrderOutcomeUnknown, Error: o.err.Error(),
		}))
	}
	return events
}

// stepEvent is portion n of an open. long and short are its order records, nil
// when none was made.
func (t *Trader) stepEvent(ctx context.Context, p *domain.Position, n int, outcome domain.StepOutcome,
	stop domain.StopReason, long, short *domain.ExchangeOrder) domain.DealEvent {
	e := domain.StepEvent{N: n, Outcome: outcome, StopReason: stop}
	if long != nil {
		e.LongClientOrderID, e.FilledBaseQty.Long = long.ClientOrderID, long.FilledBaseQty
	}
	if short != nil {
		e.ShortClientOrderID, e.FilledBaseQty.Short = short.ClientOrderID, short.FilledBaseQty
	}
	return t.event(ctx, p, domain.EventStep, e)
}

// failedOutcome is the outcome of a portion that did not complete: partial when
// anything of it filled.
func failedOutcome(long, short *domain.ExchangeOrder) domain.StepOutcome {
	if long.FilledQty.IsPositive() || short.FilledQty.IsPositive() {
		return domain.StepPartial
	}
	return domain.StepStopped
}

// appendTimeout bounds a write of events alone, which the reactor and the spread
// monitor may make with their lock held.
const appendTimeout = 5 * time.Second

// appendEvents records events that go with no write of the position. It reports
// whether they were stored.
func (t *Trader) appendEvents(ctx context.Context, events ...domain.DealEvent) bool {
	if len(events) == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), appendTimeout)
	defer cancel()
	if err := t.store.AppendDealEvents(ctx, events...); err != nil {
		t.logger.Error("record deal events", "position_id", events[0].PositionID, "kind", events[0].Kind, "error", err)
		return false
	}
	return true
}

type feedHoldKey struct {
	subject string // a position ID, or "deal:" and a deal ID
	path    orderguard.Path
}

// feedReady asks the feed gate whether the automatic order of path may be
// started on p, and records on the deal when the answer changes: held, and
// released. A position held on every check is written about once. After a
// restart the first hold is recorded again, which shows where the restart was.
func (t *Trader) feedReady(ctx context.Context, p *domain.Position, path orderguard.Path) bool {
	actor := actorFrom(orderguard.WithPath(ctx, path))
	return t.gateFeed(ctx, p, path, p.ID, func(kind domain.DealEventKind, payload any) domain.DealEvent {
		return dealevent.New(p, kind, actor, payload)
	}, t.appendEvents)
}

// gateFeed is feedReady for whatever event makes an event of and write stores;
// subject says what is held.
func (t *Trader) gateFeed(ctx context.Context, p *domain.Position, path orderguard.Path, subject string,
	event func(domain.DealEventKind, any) domain.DealEvent,
	write func(context.Context, ...domain.DealEvent) bool) bool {
	stale := t.feeds.check(ctx, p, path)

	t.holdsMu.Lock()
	defer t.holdsMu.Unlock()
	key := feedHoldKey{subject, path}
	before, held := t.holds[key]
	events := func(kind domain.DealEventKind, legs []staleLeg) []domain.DealEvent {
		out := make([]domain.DealEvent, len(legs))
		for i, l := range legs {
			out[i] = event(kind, domain.FeedEvent{
				Path: string(path), Venue: l.exchangeID, CredentialID: l.credentialID, AgeMs: l.ageMs,
			})
		}
		return out
	}
	switch {
	case len(stale) > 0 && !held:
		if write(ctx, events(domain.EventFeedHeld, stale)...) {
			if t.holds == nil {
				t.holds = make(map[feedHoldKey][]staleLeg)
			}
			t.holds[key] = stale
		}
	case len(stale) == 0 && held:
		// The age is how old the feed was when it was held.
		if write(ctx, events(domain.EventFeedReleased, before)...) {
			delete(t.holds, key)
		}
	}
	return len(stale) == 0
}
