package positionmanager

// Armed entry (issue #216): a deal that waits, with no position, until its offer
// meets the conditions stored on it, and is then opened. It is an automatic path
// that opens, orderguard.PathArmedEntry, and it is off unless switched on.
//
// What the evaluator does (armed_evaluator.go says when it wakes: every
// armedCheckInterval, and when the offer of an armed deal is written or removed),
// reading the armed deals from the database at each check of the whole, and
// evaluating a deal the same way whatever woke it:
//   - ends as expired a deal whose time has run out, whatever the switch says;
//   - reads the pair's offer by its key from the store the arbitrage worker
//     writes, never a copy the deal or a client holds, and holds the deal's
//     bounds against it: the net APR or net spread, how much can be traded at
//     the quoted prices, and the age of its quotes, which is at most
//     quote_quality.max_ticker_age whatever the deal says. An offer that does
//     not meet them is what the deal is waiting on, and nothing is written;
//   - with the offer met, asks everything else that would keep the open from
//     being sent: the feed of both legs, the credentials, a spread position's
//     target and stop-loss, the venues' order limits, the price range of a
//     stepped open, the order guard (mode, kill switch, switch, caps) and both
//     books against the max impact. A deal that any of them holds stays armed,
//     says why on its timeline once, and is tried again after armedHoldBackoff.
//
// A deal that passes all of it is handed to the executor, the one goroutine that
// sends orders that open. It asks again, claims the deal with its position in
// one transaction that only an armed, unexpired deal passes, and opens it as any
// position is opened: the guard approves every leg in one request before the
// first is sent, both books are read before each order, and each order is stored
// with its client order ID before it is sent. A stepped open also holds the feed
// and the offer against the deal before each portion.
//
// What it does not do:
//   - It keeps nothing that a decision rests on: after a restart every armed deal
//     is evaluated again from the database. What the evaluator holds of the deals
//     (the set it watches, the channels it subscribes to) is a copy of the
//     database's list, rebuilt at every check of the whole.
//   - It enters a deal at most once. A claimed deal is never armed again and its
//     open is never sent again: one whose position was still pending when
//     position-manager stopped is failed at the next start, with nothing sent.
//   - It cancels nothing. The kill switch, the mode and the switch stop opens;
//     the deal waits for them or for its expiry. An operator cancels a deal.
//   - It closes nothing and holds back no close.
//   - It reserves nothing: the caps are those of the moment of the open.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// armedCheckInterval is how often the armed deals are all evaluated, and the
	// set that is watched for offers is rebuilt from the database. It is the
	// backstop of the offers' messages: the expiry of a deal whose pair writes
	// none, a hold that is over, a message that was missed and a deal armed since
	// the last check wait for it.
	armedCheckInterval = 2 * time.Second
	// armedHoldBackoff is how long a deal that something holds is left before
	// it is tried again: what holds it is asked of the database and the venues.
	armedHoldBackoff = 10 * time.Second
	// armedQueue is how many deals can wait for the executor at once.
	armedQueue = 16
)

// armedEntries is what the evaluator and the executor share of armed deals. Its
// maps only spare work and repeated events: losing them, as a restart does,
// changes no decision.
type armedEntries struct {
	store   store.ArmedDealStore
	ready   chan domain.Deal
	now     func() time.Time
	backoff time.Duration

	mu      sync.Mutex
	queued  map[string]bool            // handed to the executor, not yet done
	retryAt map[string]time.Time       // a held deal is left until then
	said    map[string]map[string]bool // what each deal's timeline says holds it
}

func newArmedEntries(s store.ArmedDealStore) *armedEntries {
	return &armedEntries{
		store:   s,
		ready:   make(chan domain.Deal, armedQueue),
		now:     time.Now,
		backoff: armedHoldBackoff,
		queued:  make(map[string]bool),
		retryAt: make(map[string]time.Time),
		said:    make(map[string]map[string]bool),
	}
}

// WithArmedDeals sets the store of the armed deals. Without one none is entered.
func WithArmedDeals(s store.ArmedDealStore) Option {
	return func(t *Trader) { t.armed = newArmedEntries(s) }
}

// armedReady is the deals the executor is to enter; it blocks forever without
// armed entry.
func (t *Trader) armedReady() <-chan domain.Deal {
	if t.armed == nil {
		return nil
	}
	return t.armed.ready
}

// hand passes a deal to the executor, and reports whether it did. One that does
// not fit is evaluated again.
func (a *armedEntries) hand(d domain.Deal) bool {
	a.mu.Lock()
	a.queued[d.ID] = true
	a.mu.Unlock()
	select {
	case a.ready <- d:
		return true
	default:
		a.done(d.ID)
		return false
	}
}

func (a *armedEntries) done(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.queued, id)
}

// due reports whether a deal is to be evaluated now.
func (a *armedEntries) due(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.queued[id] && !a.now().Before(a.retryAt[id])
}

// forget drops what is kept of deals that are no longer armed.
func (a *armedEntries) forget(armed []domain.Deal) {
	live := make(map[string]bool, len(armed))
	for _, d := range armed {
		live[d.ID] = true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id := range a.retryAt {
		if !live[id] {
			delete(a.retryAt, id)
		}
	}
	for id := range a.said {
		if !live[id] {
			delete(a.said, id)
		}
	}
}

// listArmed reads the armed deals, and drops what is kept of the others. It
// reports false when they could not be read.
func (t *Trader) listArmed(ctx context.Context) ([]domain.Deal, bool) {
	deals, err := t.armed.store.ListArmedDeals(ctx)
	if err != nil {
		t.logger.Warn("armed entry: list armed deals", "error", err)
		return nil, false
	}
	t.armed.forget(deals)
	return deals, true
}

// checkDeals checks each of the armed deals, and returns those that can be
// entered now. It sends nothing and makes no position.
func (t *Trader) checkDeals(ctx context.Context, deals []domain.Deal) []domain.Deal {
	var ready []domain.Deal
	for i := range deals {
		if ok, _ := t.checkDeal(ctx, &deals[i]); ok {
			ready = append(ready, deals[i])
		}
	}
	return ready
}

// checkDeal ends the deal if its time has run out, and else says whether it can
// be entered now: ended when it was, ready when it can. It is the whole of what
// is asked of a deal at a check, so that whatever wakes it asks the same. It is
// not asked of a deal the executor has, or one that something holds until its
// backoff is over: those are neither ready nor ended.
func (t *Trader) checkDeal(ctx context.Context, d *domain.Deal) (ready, ended bool) {
	if t.expire(ctx, d) {
		return false, true
	}
	if !t.armed.due(d.ID) {
		return false, false
	}
	_, ok := t.checkEntry(ctx, d)
	return ok, false
}

// expire ends a deal whose time has run out, and reports whether it has: such a
// deal is not entered, whether or not the end could be written.
func (t *Trader) expire(ctx context.Context, d *domain.Deal) bool {
	now := t.armed.now().UTC()
	if d.ExpiresAt != nil && now.Before(*d.ExpiresAt) {
		return false
	}
	if d.ExpiresAt == nil { // the database stores no armed deal without one
		t.logger.Error("armed entry: a deal has no expiry, so it is not entered", "deal_id", d.ID)
		return true
	}
	expired := dealevent.OfDeal(d, domain.EventExpired, t.armedActor(ctx), domain.ExpiredEvent{ExpiresAt: *d.ExpiresAt})
	expired.At = now
	done, err := t.armed.store.ExpireDeal(ctx, d.UserID, d.ID, expired)
	switch {
	case err != nil:
		t.logger.Warn("armed entry: expire a deal", "deal_id", d.ID, "error", err)
	case done:
		t.logger.Info("armed deal expired", "deal_id", d.ID)
	}
	return true
}

func (t *Trader) armedActor(ctx context.Context) domain.Actor {
	return actorFrom(orderguard.WithPath(ctx, orderguard.PathArmedEntry))
}

// armedEntry is what entering an armed deal would do, as one evaluation found it.
type armedEntry struct {
	position *domain.Position
	bounds   domain.DealBounds
	offer    *domain.Arbitrage
}

// armedPosition is the position that entering d makes, and the bounds it is held
// to.
func armedPosition(d *domain.Deal) (*domain.Position, domain.DealBounds, error) {
	var (
		r      domain.DealRequest
		bounds domain.DealBounds
	)
	if err := json.Unmarshal(d.Request, &r); err != nil {
		return nil, bounds, fmt.Errorf("decode the request: %w", err)
	}
	if err := json.Unmarshal(d.Bounds, &bounds); err != nil {
		return nil, bounds, fmt.Errorf("decode the bounds: %w", err)
	}
	// An automatic open is never without the edge it waits for and a limit on
	// what it may cost.
	edge := bounds.MinNetAPR
	if d.Strategy == domain.ArbitrageTypeSpread {
		edge = bounds.MinNetSpread
	}
	if edge == nil || !r.MaxImpactPct.IsPositive() {
		return nil, bounds, errors.New("the deal states no minimum edge or no max impact")
	}
	p := &domain.Position{
		UserID:            d.UserID,
		DealID:            d.ID,
		Symbol:            r.Symbol,
		Status:            domain.PositionStatusPending,
		SizeType:          r.SizeType,
		RequestedSize:     r.RequestedSize,
		ArbitrageType:     d.Strategy,
		PortionSize:       r.PortionSize,
		PriceMin:          r.PriceMin,
		PriceMax:          r.PriceMax,
		MaxImpactPct:      r.MaxImpactPct,
		Leverage:          r.Leverage,
		MarginCapital:     r.MarginCapital,
		TargetSpreadPct:   r.TargetSpreadPct,
		StopLossSpreadPct: r.StopLossSpreadPct,
		MaxHoldDuration:   r.MaxHoldDuration,
		LongExchangeID:    r.LongExchangeID,
		LongCredentialID:  r.LongCredentialID,
		ShortExchangeID:   r.ShortExchangeID,
		ShortCredentialID: r.ShortCredentialID,
	}
	if r.PortionSize.IsPositive() {
		steps, rem := r.RequestedSize.QuoRem(r.PortionSize, 0)
		if rem.IsPositive() {
			steps = steps.Add(decimal.NewFromInt(1))
		}
		p.StepsTotal = int(steps.IntPart())
	}
	return p, bounds, nil
}

// checkEntry reports whether d can be entered now, with what entering it would
// do. An offer that does not meet the deal's bounds is what it waits for;
// anything else that holds it is said on its timeline.
func (t *Trader) checkEntry(ctx context.Context, d *domain.Deal) (*armedEntry, bool) {
	p, bounds, err := armedPosition(d)
	if err != nil {
		t.armed.wait(d.ID)
		t.logger.Error("armed entry: a deal cannot be entered", "deal_id", d.ID, "error", err)
		return nil, false
	}
	offer, err := t.offerOf(ctx, p)
	if err != nil {
		t.armed.wait(d.ID)
		t.logger.Warn("armed entry: read the offer", "deal_id", d.ID, "error", err)
		return nil, false
	}
	if offer == nil || t.entryBounds(bounds).Shortfall(*offer, t.armed.now()) != nil {
		return nil, false
	}

	if !t.armedFeedReady(ctx, d, p) {
		t.armed.wait(d.ID)
		return nil, false
	}
	if signature, rule, _, _, why := t.whyNotEnter(ctx, p); why != nil {
		t.holdDeal(ctx, d, signature, rule, why)
		return nil, false
	}
	return &armedEntry{position: p, bounds: bounds, offer: offer}, true
}

// entryBounds are the bounds of a deal with the age of the offer's quotes
// limited to what a quote may be for an order to be decided on it.
func (t *Trader) entryBounds(b domain.DealBounds) domain.DealBounds {
	if most := t.quality.MaxTickerAge.Milliseconds(); most > 0 && (b.MaxOfferAgeMs <= 0 || b.MaxOfferAgeMs > most) {
		b.MaxOfferAgeMs = most
	}
	return b
}

// offerOf is the opportunity of p's pair, strategy and direction, nil when none
// is listed.
func (t *Trader) offerOf(ctx context.Context, p *domain.Position) (*domain.Arbitrage, error) {
	if t.marketStore == nil {
		return nil, errors.New("no market data store")
	}
	a, err := t.marketStore.GetArbitrage(ctx, p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	if err != nil || a == nil {
		return nil, err
	}
	if long, short := a.Direction(); long != p.LongExchangeID || short != p.ShortExchangeID {
		return nil, nil
	}
	return a, nil
}

// whyNotEnter is why an open of p would not be sent now, apart from its offer and
// its feed; why is nil when it would. signature tells one reason from another,
// so that each is said once. It sizes p's orders and writes p's contract sizes.
// When nothing refuses, plan is the orders and books what the books said of the
// first of them, nil without a max impact.
func (t *Trader) whyNotEnter(ctx context.Context, p *domain.Position) (signature string, rule domain.NotSentRule,
	plan []decimal.Decimal, books *openBooks, why error) {
	// The client each leg's order would go through, as the open gets it: it
	// reads the credential and asks the venue nothing.
	for _, leg := range []string{"long", "short"} {
		if _, err := t.tradingExchangeForLeg(ctx, p, leg); err != nil {
			return "credential/" + leg, domain.RuleCredential, nil, nil, fmt.Errorf("the %s leg cannot be traded: %w", leg, err)
		}
	}

	if p.HasSpreadThresholds() {
		if signature, err := t.spreadThresholdsMet(ctx, p); err != nil {
			return signature, domain.RuleSpreadThreshold, nil, nil, err
		}
	}

	plan, err := t.plannedOrders(ctx, p)
	if err != nil {
		return "order_limits", domain.RuleOrderLimits, nil, nil, err
	}
	if isStepped(p) {
		if ok, reason := t.checkPriceRange(ctx, p); !ok {
			return "price", domain.RulePriceExceeded, nil, nil, errors.New(reason)
		}
	}

	ctx = orderguard.WithPath(ctx, orderguard.PathArmedEntry)
	if err := t.guard.Precheck(ctx, t.openRequest(p, true, plan...)); err != nil {
		signature = "order_guard"
		if refusal, ok := orderguard.AsRefusal(err); ok {
			signature += "/" + string(refusal.Rule)
		}
		return signature, domain.RuleOrderGuard, nil, nil, err
	}

	// Last, as it asks both venues.
	books, err = t.checkMaxImpact(ctx, p, plan[0], decimal.Zero, decimal.Zero)
	if err != nil {
		return "depth", domain.RuleDepth, nil, nil, err
	}
	return "", "", plan, books, nil
}

// spreadThresholdsMet is an error when the target or the stop-loss of p is
// already met, or cannot be checked: the spread monitor would close the position
// as soon as it opened (issue #61).
func (t *Trader) spreadThresholdsMet(ctx context.Context, p *domain.Position) (string, error) {
	long, err := t.fetchTicker(ctx, p.LongExchangeID, p.Symbol)
	if err != nil {
		return "spread/unread", fmt.Errorf("target and stop-loss cannot be checked: %w", err)
	}
	short, err := t.fetchTicker(ctx, p.ShortExchangeID, p.Symbol)
	if err != nil {
		return "spread/unread", fmt.Errorf("target and stop-loss cannot be checked: %w", err)
	}
	exit, err := domain.ExitSpreadPct(long, short, time.Now(), t.quality)
	if err != nil {
		return "spread/unusable", fmt.Errorf("target and stop-loss cannot be checked: %w", err)
	}
	if reason, met := p.SpreadCloseReason(exit); met {
		return "spread/" + string(reason), fmt.Errorf("the %s is already met at an exit spread of %s%%, "+
			"so the position would be closed as soon as it opened", reason, exit.StringFixed(4))
	}
	return "", nil
}

// plannedOrders is the base quantity of each order an open of p would send now,
// sized as the open sizes it, but at the stored tickers: the venues' accounts are
// not asked for a price until the open. It refuses a size a venue would not take.
func (t *Trader) plannedOrders(ctx context.Context, p *domain.Position) ([]decimal.Decimal, error) {
	longCS, shortCS, err := t.resolveLegContractSizes(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("resolve contract sizes: %w", err)
	}
	p.LongContractSize, p.ShortContractSize = longCS, shortCS

	total, portion := p.RequestedSize, p.PortionSize
	if p.SizeType == domain.SizeTypePrice {
		var sum, n decimal.Decimal
		for _, venue := range []string{p.LongExchangeID, p.ShortExchangeID} {
			ticker, err := t.fetchTicker(ctx, venue, p.Symbol)
			if err != nil {
				continue
			}
			if price := ordersize.PriceOf(ticker); price.IsPositive() {
				sum, n = sum.Add(price), n.Add(decimal.NewFromInt(1))
			}
		}
		if n.IsZero() {
			return nil, fmt.Errorf("no price for %s, so a size in money cannot be converted", p.Symbol)
		}
		price := sum.Div(n)
		total, portion = total.Div(price), portion.Div(price)
	}

	limits, err := t.loadOrderLimits(ctx, p, longCS, shortCS)
	if err != nil {
		return nil, fmt.Errorf("load order limits: %w", err)
	}
	var plan []decimal.Decimal
	if isStepped(p) {
		plan = ordersize.Plan(total, portion, p.StepsTotal, limits.floorTo(p))
	} else {
		plan = []decimal.Decimal{ordersize.FloorToStep(total, limits.floorTo(p))}
	}
	if len(plan) == 0 {
		return nil, errors.New("the size is less than one order")
	}
	if err := t.checkOrders(ctx, p, limits, plan...); err != nil {
		return nil, err
	}
	for _, qty := range plan {
		if !qty.IsPositive() {
			return nil, errors.New("the size is less than one step of the venues")
		}
	}
	return plan, nil
}

// wait leaves a held deal for a while.
func (a *armedEntries) wait(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retryAt[id] = a.now().Add(a.backoff)
}

// holdDeal leaves a deal armed for a while and says why on its timeline, once
// for each signature.
func (t *Trader) holdDeal(ctx context.Context, d *domain.Deal, signature string, rule domain.NotSentRule, why error) {
	a := t.armed
	a.wait(d.ID)

	a.mu.Lock()
	said := a.said[d.ID][signature]
	a.mu.Unlock()
	if said {
		return
	}
	t.logger.Info("armed deal not entered, it waits", "deal_id", d.ID, "rule", rule, "error", why)
	notSent := dealevent.OfDeal(d, domain.EventNotSent, t.armedActor(ctx),
		domain.NotSentEvent{What: "open", Rule: rule, Detail: why.Error()})
	if !t.appendDealsEvents(ctx, notSent) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.said[d.ID] == nil {
		a.said[d.ID] = make(map[string]bool)
	}
	a.said[d.ID][signature] = true
}

// appendDealsEvents records events of deals that have no position. It reports
// whether they were stored.
func (t *Trader) appendDealsEvents(ctx context.Context, events ...domain.DealEvent) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), appendTimeout)
	defer cancel()
	if err := t.armed.store.AppendEventsOfDeals(ctx, events...); err != nil {
		t.logger.Error("record deal events", "deal_id", events[0].DealID, "kind", events[0].Kind, "error", err)
		return false
	}
	return true
}

// armedFeedReady is the feed gate for an armed deal, which has no position yet:
// a hold and its release are recorded on the deal.
func (t *Trader) armedFeedReady(ctx context.Context, d *domain.Deal, p *domain.Position) bool {
	actor := t.armedActor(ctx)
	return t.gateFeed(ctx, p, orderguard.PathArmedEntry, "deal:"+d.ID,
		func(kind domain.DealEventKind, payload any) domain.DealEvent {
			return dealevent.OfDeal(d, kind, actor, payload)
		}, t.appendDealsEvents)
}

// enterArmed enters a deal the evaluator found ready. Only the executor calls
// it, so that no two approvals of an open are asked at once.
func (t *Trader) enterArmed(ctx context.Context, d domain.Deal) {
	defer t.armed.done(d.ID)
	if t.expire(ctx, &d) {
		return
	}
	// Asked again: it may have waited for the executor.
	entry, ok := t.checkEntry(ctx, &d)
	if !ok {
		return
	}
	ctx = orderguard.WithPath(ctx, orderguard.PathArmedEntry)
	now := t.armed.now().UTC()
	d.OfferAtCreate = domain.Offer{
		Schema: domain.OfferSchemaV1, Key: d.OpportunityKey, Version: entry.offer.Version,
		Arbitrage: entry.offer, ReadAt: now,
	}
	event := domain.TriggeredEvent{OfferVersion: entry.offer.Version, EntryTopUSD: entry.offer.EntryTopUSD()}
	if edge, ok := entry.offer.NetEdge(); ok {
		if entry.offer.Type == domain.ArbitrageTypeSpread {
			event.NetSpreadPct = decimal.NewNullDecimal(edge)
		} else {
			event.NetAPRPct = decimal.NewNullDecimal(edge)
		}
	}
	triggered := dealevent.OfDeal(&d, domain.EventTriggered, actorFrom(ctx), event)
	triggered.At = now

	p := entry.position
	claimed, err := t.armed.store.EnterArmedDeal(ctx, &d, p, triggered)
	switch {
	case err != nil:
		t.armed.wait(d.ID)
		t.logger.Warn("armed entry: claim a deal", "deal_id", d.ID, "error", err)
		return
	case !claimed:
		t.logger.Info("armed entry: the deal is no longer armed", "deal_id", d.ID)
		return
	}
	t.logger.Info("armed deal triggered", "deal_id", d.ID, "position_id", p.ID, "symbol", p.Symbol,
		"long_exchange", p.LongExchangeID, "short_exchange", p.ShortExchangeID)

	if err := t.runOpen(ctx, p.UserID, p.ID, t.armedGate(entry.bounds)); err != nil {
		t.logUnfinished(ctx, "open of an armed deal failed", p.ID, err)
	}
}

// openGate says whether the next portion of a stepped open may still be sent,
// and what kept it when not. Nil asks nothing.
type openGate func(ctx context.Context, p *domain.Position) (domain.NotSentRule, error)

// armedGate holds each portion of an armed open to what the deal was entered on:
// a current feed of both legs, and an offer that still meets its bounds.
func (t *Trader) armedGate(bounds domain.DealBounds) openGate {
	return func(ctx context.Context, p *domain.Position) (domain.NotSentRule, error) {
		if stale := t.feeds.check(ctx, p, orderguard.PathArmedEntry); len(stale) > 0 {
			venues := make([]string, len(stale))
			for i, leg := range stale {
				venues[i] = leg.exchangeID
			}
			return domain.RuleFeed, fmt.Errorf("the position feed of %s is not current", strings.Join(venues, " and "))
		}
		offer, err := t.offerOf(ctx, p)
		switch {
		case err != nil:
			return domain.RuleOffer, fmt.Errorf("the opportunity cannot be read: %w", err)
		case offer == nil:
			return domain.RuleOffer, errors.New("the opportunity is not listed any more")
		}
		if short := t.entryBounds(bounds).Shortfall(*offer, time.Now()); short != nil {
			return domain.RuleOffer, errors.New(short.Message)
		}
		return "", nil
	}
}

// failUnsentArmedOpens fails the positions of armed deals that were claimed and
// not sent before position-manager stopped. Nothing was sent for one that is
// still pending: the open writes "opening" first. It is not sent now, as what it
// was entered on may be long gone.
func (t *Trader) failUnsentArmedOpens(ctx context.Context) {
	positions, err := t.armed.store.ListUnsentArmedPositions(ctx)
	if err != nil {
		t.logger.Error("armed entry: list unsent positions", "error", err)
		return
	}
	ctx = orderguard.WithPath(ctx, orderguard.PathArmedEntry)
	for i := range positions {
		p := &positions[i]
		cause := errors.New("position-manager stopped before the first order of this armed entry; nothing was sent")
		t.logger.LogAttrs(ctx, slog.LevelWarn, "armed entry: an open was not sent before a stop",
			slog.String("position_id", p.ID), slog.String("symbol", p.Symbol))
		_ = t.failPosition(ctx, p, fmt.Errorf("open not sent: %w", cause),
			t.notSent(ctx, p, "open", domain.RuleInterrupted, cause))
	}
}
