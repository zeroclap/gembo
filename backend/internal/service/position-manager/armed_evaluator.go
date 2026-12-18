package positionmanager

// What wakes the armed evaluator (issue #252; armed.go says what it does once
// awake). Two things:
//
//   - A tick, every armedCheckInterval, lists the armed deals from the database,
//     ends those whose time has run out, and evaluates each. It is also the
//     backstop of everything below: it rebuilds the set of deals that are watched
//     for offers, and the subscription that goes with it, so that a deal armed
//     since the last tick is watched, one that ended or was entered is dropped,
//     and a subscription that failed is made again. The expiry of a deal whose
//     pair writes no offer, a deal whose hold is over, an offer message that was
//     missed (Pub/Sub is fire and forget), and a restart, which watches nothing
//     until its first tick, wait for it.
//   - A message on the channel of an armed deal's pair (rediskey.ArbitragePairPubSub,
//     which arbitrage-worker publishes on when it writes the pair's opportunity or
//     removes it, issue #250). The evaluator evaluates the deals of that channel at
//     most once per min_symbol_interval each: a message that arrives sooner is read
//     when the interval is over, from the newest offer, so that the offer that
//     meets a deal's bounds is not left to the tick. A message is only the cause:
//     the offer is read from the store by its key, as the tick reads it, and
//     judged by the one function, Trader.checkDeal. A removal is a message too, and
//     reading it finds no offer: the deal keeps waiting. Nothing ends a deal but
//     its expiry and an operator.
//
// What a message cannot do that the tick could not:
//   - It does not enter a deal. An evaluation that finds one ready hands it to the
//     executor, the one goroutine that claims a deal and sends orders. The executor
//     asks everything again, and the claim is one conditional statement that only
//     an armed, unexpired deal passes. So an evaluation of a copy that is up to a
//     tick old, such as a deal that was cancelled since, enters nothing.
//   - It does not ask again of a deal that something holds. A deal that the feed
//     gate, the guard, thin books, the credentials or the venues' limits hold is
//     left for armedHoldBackoff, as at the tick: a message for it is dropped, and
//     the tick asks when the backoff is over. Without that, an offer that meets
//     the bounds would read both books on every message.
//   - It does not hand a deal over twice. A deal handed to the executor is no longer
//     watched until the tick lists it again (it is not listed once it is claimed),
//     and the executor's queue holds it meanwhile.
//
// Nothing in memory decides anything: the set is a copy of the database's list,
// rebuilt at every tick; a restart starts with none; and the offers are read, not
// carried by the messages.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// armedOfferBuffer is how many messages the subscription holds while the
// evaluator is busy, such as while it asks both venues for their books. A message
// that finds it full is dropped, and the tick covers it.
const armedOfferBuffer = 1 << 10

// armedEvaluator decides when the armed deals are evaluated.
type armedEvaluator struct {
	trader *Trader
	logger *slog.Logger
	// minEval is the least time between two evaluations of one deal on a message.
	minEval time.Duration
	// ticks wakes the evaluator to evaluate every deal. Nil is every
	// armedCheckInterval; a test gives it ticks of its own.
	ticks <-chan time.Time
	// open makes the subscription to the pair channels, with none subscribed.
	// Nil is no subscription: the deals are evaluated on the tick only.
	open openChannels

	// What follows is the evaluator's own, touched only by the goroutine that runs it.
	sub     channelSubscription
	offers  <-chan *goredis.Message // nil until run reads them, and once they stop
	watched map[string]*armedWatch  // by deal ID
	// byChannel is the watched deals of each pair channel, and subscribed the
	// channels that the subscription holds.
	byChannel  map[string][]*armedWatch
	subscribed map[string]bool
}

// armedWatch is an armed deal that is evaluated on the offer of its pair.
type armedWatch struct {
	// deal is as it was last listed. Its request and bounds do not change; what
	// does is read again by the executor and the claim.
	deal    domain.Deal
	channel string
	// offered is that the pair's offer was written or removed and no evaluation
	// has read it.
	offered bool
	// last is when the deal was last evaluated on a message.
	last time.Time
}

func newArmedEvaluator(t *Trader) *armedEvaluator {
	return &armedEvaluator{
		trader:  t,
		logger:  t.logger.With("component", "armed-evaluator"),
		minEval: t.eventInterval(),
		open: func(ctx context.Context) channelSubscription {
			if t.redis == nil {
				return nil
			}
			// No channel yet: the evaluator adds them as it learns of deals.
			return t.redis.Subscribe(ctx)
		},
		watched:    make(map[string]*armedWatch),
		byChannel:  make(map[string][]*armedWatch),
		subscribed: make(map[string]bool),
	}
}

// runArmedEvaluator evaluates the armed deals until ctx is cancelled.
func (t *Trader) runArmedEvaluator(ctx context.Context) error {
	return newArmedEvaluator(t).run(ctx)
}

// run evaluates the armed deals on the tick, and on a message of the pair of a
// deal that is watched.
func (e *armedEvaluator) run(ctx context.Context) error {
	ticks := e.ticks
	if ticks == nil {
		tick := time.NewTicker(armedCheckInterval)
		defer tick.Stop()
		ticks = tick.C
	}
	wake := time.NewTimer(time.Hour)
	wake.Stop()
	defer wake.Stop()

	if e.open != nil {
		if e.sub = e.open(ctx); e.sub != nil {
			defer func() { _ = e.sub.Close() }()
			e.offers = e.sub.Channel(goredis.WithChannelSize(armedOfferBuffer))
		}
	}

	e.logger.Info("armed entry evaluator started", "interval", armedCheckInterval,
		"min_offer_interval", e.minEval, "on_offers", e.sub != nil)

	for {
		// The deals whose offer changed and are due are evaluated before anything
		// else is read; those that are not are waited for.
		if next := e.evaluateOffered(ctx); next.IsZero() {
			wake.Stop()
		} else {
			wake.Reset(max(next.Sub(e.trader.armed.now()), 0))
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
			for _, d := range e.tick(ctx) {
				e.handOver(ctx, d)
			}
		case msg, ok := <-e.offers:
			if !ok {
				// The tick goes on alone.
				e.logger.Warn("the offer subscription ended; deals are evaluated on the tick only")
				e.offers = nil
				continue
			}
			e.offer(msg.Channel)
			e.drainOffers()
		case <-wake.C:
		}
	}
}

// tick lists the armed deals, watches them and nothing else, and checks each. It
// returns those that can be entered now. The subscription is made before the
// offers are read, so that an offer written between the two is heard.
func (e *armedEvaluator) tick(ctx context.Context) []domain.Deal {
	deals, ok := e.trader.listArmed(ctx)
	if !ok {
		return nil
	}
	e.sync(deals)
	e.reconcile(ctx)
	return e.trader.checkDeals(ctx, deals)
}

// handOver passes a deal that is ready to the executor, and stops watching it:
// from here on the executor has it, and the tick lists it again only if it is
// still armed after that.
func (e *armedEvaluator) handOver(ctx context.Context, d domain.Deal) {
	if !e.trader.armed.hand(d) {
		return // the executor's queue is full: it is evaluated again
	}
	delete(e.watched, d.ID)
	e.reconcile(ctx)
}

// drainOffers reads the messages that are waiting, up to maxQuoteDrain, so that
// the offers written together are evaluated together.
func (e *armedEvaluator) drainOffers() {
	for range maxQuoteDrain {
		select {
		case msg, ok := <-e.offers:
			if !ok {
				return // run sees the end when it next reads
			}
			e.offer(msg.Channel)
		default:
			return
		}
	}
}

// offer notes that the offer of the pair on channel was written or removed.
func (e *armedEvaluator) offer(channel string) {
	for _, w := range e.byChannel[channel] {
		w.offered = true
	}
}

// evaluateOffered evaluates each watched deal whose offer changed and that has
// not been evaluated for minEval, and returns when the next that is waiting is
// due, or the zero time if none is.
func (e *armedEvaluator) evaluateOffered(ctx context.Context) (next time.Time) {
	dropped := false
	for _, w := range e.watched {
		if !w.offered {
			continue
		}
		if due := w.last.Add(e.minEval); e.trader.armed.now().Before(due) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		if e.evaluate(ctx, w) {
			dropped = true
		}
	}
	if dropped {
		e.reconcile(ctx)
	}
	return next
}

// evaluate checks a watched deal as the tick does, on the offer in the store, and
// notes that it has been: whatever change was waiting is read by it. It reports
// whether the deal is no longer watched, because it ended or is with the executor.
func (e *armedEvaluator) evaluate(ctx context.Context, w *armedWatch) (dropped bool) {
	a := e.trader.armed
	w.offered = false
	w.last = a.now()

	d := w.deal
	ready, ended := e.trader.checkDeal(ctx, &d)
	if ended || (ready && a.hand(d)) {
		delete(e.watched, d.ID)
		return true
	}
	return false
}

// armedChannel is the channel the offers of a deal's pair are published on.
func armedChannel(d *domain.Deal) (string, error) {
	var r domain.DealRequest
	if err := json.Unmarshal(d.Request, &r); err != nil {
		return "", fmt.Errorf("decode the request: %w", err)
	}
	if r.Symbol == "" || r.LongExchangeID == "" || r.ShortExchangeID == "" {
		return "", errors.New("the request names no pair")
	}
	return rediskey.ArbitragePairPubSub(string(d.Strategy), r.Symbol, r.LongExchangeID, r.ShortExchangeID), nil
}

// sync makes the watched deals those of the list. A deal whose pair cannot be
// told is not watched: the tick says why it cannot be entered.
func (e *armedEvaluator) sync(deals []domain.Deal) {
	listed := make(map[string]bool, len(deals))
	for i := range deals {
		d := &deals[i]
		channel, err := armedChannel(d)
		if err != nil {
			continue
		}
		listed[d.ID] = true
		if w, ok := e.watched[d.ID]; ok {
			w.deal = *d
			continue
		}
		e.watched[d.ID] = &armedWatch{deal: *d, channel: channel}
	}
	for id := range e.watched {
		if !listed[id] {
			delete(e.watched, id)
		}
	}
}

// reconcile makes the subscription hold the pair channels of the watched deals
// and nothing else: it subscribes what is missing and drops what no deal needs. A
// subscription that cannot be made is tried again at the next call, which the
// tick makes.
func (e *armedEvaluator) reconcile(ctx context.Context) {
	byChannel := make(map[string][]*armedWatch, len(e.byChannel))
	for _, w := range e.watched {
		byChannel[w.channel] = append(byChannel[w.channel], w)
	}
	e.byChannel = byChannel
	if e.sub == nil {
		return // not running, or no subscription: the tick evaluates alone
	}

	var add, drop []string
	for ch := range byChannel {
		if !e.subscribed[ch] {
			add = append(add, ch)
		}
	}
	for ch := range e.subscribed {
		if _, ok := byChannel[ch]; !ok {
			drop = append(drop, ch)
		}
	}
	if len(add) > 0 {
		if err := e.sub.Subscribe(ctx, add...); err != nil {
			e.logger.Warn("armed entry: subscribe to offer channels", "channels", len(add), "error", err)
		} else {
			for _, ch := range add {
				e.subscribed[ch] = true
			}
		}
	}
	if len(drop) > 0 {
		if err := e.sub.Unsubscribe(ctx, drop...); err != nil {
			e.logger.Warn("armed entry: unsubscribe from offer channels", "channels", len(drop), "error", err)
		}
		// A message of a channel nobody watches is ignored, so a channel that could
		// not be left is as good as left.
		for _, ch := range drop {
			delete(e.subscribed, ch)
		}
	}
}
